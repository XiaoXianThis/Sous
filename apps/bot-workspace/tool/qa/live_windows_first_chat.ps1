# Hosted-only native first-chat gate; all drivers are scoped to the installed QA PID.
param([Parameter(Mandatory)][string]$Setup)
$ErrorActionPreference = 'Stop'
if ($env:GITHUB_ACTIONS -cne 'true' -or $env:RUNNER_ENVIRONMENT -cne 'github-hosted' -or
    $env:PROCESSOR_ARCHITECTURE -ne 'AMD64' -or -not $env:RUNNER_TEMP) {
    throw 'This installer QA gate requires a disposable GitHub-hosted Windows x64 runner.'
}
$uninstallKey = 'Microsoft\Windows\CurrentVersion\Uninstall\{49F5C0D7-93F5-4C0E-9F97-9DF75B16C4A1}_is1'
foreach ($root in @('HKCU:\Software', 'HKLM:\Software', 'HKLM:\Software\WOW6432Node')) {
    if (Test-Path -LiteralPath (Join-Path $root $uninstallKey)) {
        throw 'A pre-existing Bot Workspace installation prevents a clean install test.'
    }
}
$setupPath = (Get-Item -LiteralPath $Setup).FullName
$python = (Get-Command python -CommandType Application).Source
$work = Join-Path $env:RUNNER_TEMP ('bot-workspace-first-chat-' + [guid]::NewGuid().ToString('N'))
$ompHome = Join-Path $work 'omp-home'
$data = Join-Path $work 'app-data'
$install = Join-Path $work 'install'
$report = Join-Path $env:RUNNER_TEMP 'bot-workspace-first-chat-evidence.txt'
$providerTool = Join-Path $PSScriptRoot 'windows_local_model.py'
[void](New-Item -ItemType Directory -Path $work)
function Record([string]$Line) {
    Write-Host $Line
    Add-Content -LiteralPath $report -Value $Line -Encoding utf8
}
function Run-Model([string]$Action) {
    $raw = & $python $providerTool $Action --home $ompHome
    $code = $LASTEXITCODE
    $receipt = ($raw -join "`n") | ConvertFrom-Json
    Record "provider_$Action`_exit=$code"
    if ($code -ne 0 -or $receipt.status -cne 'ok') {
        throw "Private local model $Action did not complete; raw receipt withheld."
    }
    return $receipt
}

function Run-VisualFirstChat {
    $cachePython = Join-Path $env:RUNNER_TOOL_CACHE 'Python/3.12.10/x64/python.exe'
    if (-not (Test-Path -LiteralPath $cachePython -PathType Leaf)) {
        throw 'Pinned Python 3.12.10 x64 is not present in the hosted tool cache.'
    }
    $venv = Join-Path $work 'visual-venv'
    & $cachePython -m venv $venv
    if ($LASTEXITCODE -ne 0) { throw 'Could not create the disposable OCR environment.' }
    $visualPython = Join-Path $venv 'Scripts/python.exe'
    $rapidWheel = 'https://files.pythonhosted.org/packages/59/07/203065283bba0c5e9c10af3602dc25ab3e59ee54dc2d1d22c8faeabf5ed8/rapidocr-3.10.0-py3-none-any.whl#sha256=2fc34e26cd0f48514804a94f8832283039c7334076bff60768b1fed9ad068050'
    $onnxWheel = 'https://files.pythonhosted.org/packages/a9/3e/27039badc39a1b01628b6b40b1ff1bf4a886e6dfb2f311c483606b7c86f7/onnxruntime-1.32.0-cp312-cp312-win_amd64.whl#sha256=efe7456952c243a05a53d5b8732953625144642c2f3989094277f6217f0c0c40'
    & $visualPython -m pip --isolated install --disable-pip-version-check --no-input --only-binary=:all: `
        --index-url https://pypi.org/simple $rapidWheel $onnxWheel
    if ($LASTEXITCODE -ne 0) { throw 'Could not install pinned local OCR wheels.' }
    Record 'ocr=rapidocr/3.10.0+onnxruntime/1.32.0; python=3.12.10; local_inference=true'
    $receipt = Join-Path $work 'visual-receipt.json'
    & $visualPython (Join-Path $PSScriptRoot 'windows_visual_first_chat.py') --pid $app.Id `
        --exe $appExe --data $data --provider $provider.provider --model $provider.model_id --receipt $receipt
    $code = $LASTEXITCODE
    Record "visual_exit=$code"
    if (-not (Test-Path -LiteralPath $receipt -PathType Leaf)) { throw 'Visual driver did not persist its receipt.' }
    $visual = Get-Content -LiteralPath $receipt -Raw | ConvertFrom-Json
    Record ($visual | ConvertTo-Json -Compress -Depth 8)
    if ($code -ne 0 -or $visual.schema -cne 'bot-workspace/windows-visual-first-chat/v1' -or $visual.status -cne 'ok') {
        throw 'Visual first-chat postconditions did not pass.'
    }
}

$app = $null
$provisioned = $false
$cleaned = $true
try {
    Record "candidate=$env:GITHUB_SHA"
    Record ('setup_sha256=' + (Get-FileHash -LiteralPath $setupPath -Algorithm SHA256).Hash.ToLowerInvariant())
    Record "setup_bytes=$((Get-Item -LiteralPath $setupPath).Length)"
    Record "setup_authenticode=$((Get-AuthenticodeSignature -FilePath $setupPath).Status)"
    $installed = Start-Process -FilePath $setupPath -Wait -PassThru -ArgumentList @(
        '/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', '/NORESTARTAPPLICATIONS',
        ('/DIR="{0}"' -f $install), ('/LOG="{0}"' -f (Join-Path $work 'installer.log'))
    )
    Record "install_exit=$($installed.ExitCode)"
    if ($installed.ExitCode -ne 0) { throw 'Disposable silent install failed.' }
    $appExe = Join-Path $install 'bot_workspace.exe'
    $omp = Join-Path $install 'runtime/omp.exe'
    $lock = Get-Content -LiteralPath (Join-Path $PSScriptRoot '../omp.lock') -Raw | ConvertFrom-StringData
    $ompHash = (Get-FileHash -LiteralPath $omp -Algorithm SHA256).Hash.ToLowerInvariant()
    if ($ompHash -cne $lock.OMP_SHA256_WINDOWS_X64) { throw 'Installer bundled OMP digest does not match its lock.' }
    Record "bundled_omp_sha256=$ompHash"
    $provider = Run-Model 'provision'
    $provisioned = $true
    if ($provider.provider -cne 'llama-qa' -or $provider.model_id -cne 'qwen3-1.7b') {
        throw 'Model identity does not match the shared Windows/macOS QA provider.'
    }
    Record 'provider_model=llama-qa/qwen3-1.7b'
    $null = Run-Model 'preflight'
    # Only the provider definition exists here; never copy OMP credentials.
    Get-ChildItem Env: | Where-Object { $_.Name -match '^(OMP|PI|CLAUDE|ANTHROPIC|OPENAI|GOOGLE|GEMINI)_' } |
        ForEach-Object { Remove-Item -LiteralPath ('Env:' + $_.Name) }
    $env:HOME = $ompHome
    $env:USERPROFILE = $ompHome
    $env:HOMEDRIVE = [IO.Path]::GetPathRoot($ompHome).TrimEnd('\')
    $env:HOMEPATH = $ompHome.Substring($env:HOMEDRIVE.Length)
    $env:APPDATA = Join-Path $ompHome 'roaming'
    $env:LOCALAPPDATA = Join-Path $ompHome 'local'
    foreach ($kind in @('CACHE', 'CONFIG', 'DATA', 'STATE')) {
        [Environment]::SetEnvironmentVariable("XDG_${kind}_HOME", (Join-Path $ompHome "xdg-$kind"), 'Process')
    }
    $env:BOT_WORKSPACE_DATA_DIR = $data
    if (Test-Path -LiteralPath $data) { throw 'GUI first chat requires no prior app data.' }
    $app = Start-Process -FilePath $appExe -WorkingDirectory $work -PassThru
    $windowDeadline = [DateTime]::UtcNow.AddSeconds(30)
    while (-not $app.HasExited -and $app.MainWindowHandle -eq 0 -and [DateTime]::UtcNow -lt $windowDeadline) {
        Start-Sleep -Milliseconds 200
        $app.Refresh()
    }
    if ($app.HasExited -or $app.MainWindowHandle -eq 0) { throw 'Installed QA app did not expose a main window.' }
    Record 'native_window_visible=true'
    try {
        & (Join-Path $PSScriptRoot 'windows_first_chat.ps1') -ProcessId $app.Id -Exe $appExe `
            -Provider $provider.provider -Model $provider.model_id | Tee-Object -FilePath $report -Append
    } catch {
        # Fall back only if neither accessibility backend found the initial control.
        # Do not try the visual route after a potentially state-changing action.
        $last = Get-Content -LiteralPath $report -Tail 1 | ConvertFrom-Json -ErrorAction SilentlyContinue
        if ($last.schema -cne 'bot-workspace/windows-first-chat/v1' -or $last.status -cne 'skip' -or
            $last.phase -cne 'settings' -or $last.reason -cne 'SETTINGS_NOT_VISIBLE') { throw }
        Run-VisualFirstChat
    }
    Record 'first_chat=passed_exact_visible_reply'
} finally {
    try {
        if ($null -ne $app -and -not $app.HasExited) {
            # Runner teardown, not evidence of user-visible tray exit.
            $app.Kill($true)
            $cleaned = $app.WaitForExit(10000)
        }
    } finally {
        if ($provisioned) { $null = Run-Model 'teardown' }
    }
    if (-not $cleaned) { throw 'Isolated app did not exit after runner teardown.' }
}

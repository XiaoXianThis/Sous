# Hosted-only native first-chat gate; all drivers are scoped to the installed QA PID.
param(
    [Parameter(Mandatory)][string]$Setup,
    [ValidateSet('accessibility', 'visual')][string]$Driver = 'accessibility',
    [ValidateSet('qwen3-1.7b', 'qwen3-0.6b')][string]$Model = 'qwen3-1.7b',
    [ValidatePattern('^[0-9a-fA-F]{64}$')][string]$ExpectedSetupSha256
)
$ErrorActionPreference = 'Stop'
if ($env:GITHUB_ACTIONS -cne 'true' -or $env:RUNNER_ENVIRONMENT -cne 'github-hosted' -or
    $env:PROCESSOR_ARCHITECTURE -ne 'AMD64' -or -not $env:RUNNER_TEMP) {
    throw 'This installer QA gate requires a disposable GitHub-hosted Windows x64 runner.'
}
if ($Model -eq 'qwen3-0.6b' -and $Driver -ne 'visual') {
    throw 'The alternate QA model requires the visual gate with the matched native control.'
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
    $options = if ($Action -eq 'provision') { @('--model', $Model) } else { @() }
    $raw = & $python $providerTool $Action --home $ompHome @options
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
        --exe $appExe --data $data --provider $provider.provider --model $provider.model_id `
        --metrics-port $provider.port --receipt $receipt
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
    Record "qa_commit=$env:GITHUB_SHA"
    $setupHash = (Get-FileHash -LiteralPath $setupPath -Algorithm SHA256).Hash.ToLowerInvariant()
    Record "setup_sha256=$setupHash"
    if ($ExpectedSetupSha256 -and $setupHash -ne $ExpectedSetupSha256) {
        throw 'Refusing to install an artifact that does not match its expected SHA-256.'
    }
    Record "driver=$Driver"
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
    if ($provider.provider -cne 'llama-qa' -or $provider.model_id -cne $Model) {
        throw 'Model identity does not match the selected pinned QA provider.'
    }
    Record "provider_model=llama-qa/$Model"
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
    if ($Model -eq 'qwen3-0.6b') {
        $probe = Join-Path $PSScriptRoot 'windows_model_control.py'
        $rawControl = & $python $probe --omp $omp --home $ompHome --port $provider.port --model $Model
        $controlExit = $LASTEXITCODE
        Record "native_model_control_exit=$controlExit"
        $control = ($rawControl -join "`n") | ConvertFrom-Json
        Record ($control | ConvertTo-Json -Compress -Depth 8)
        if ($controlExit -ne 0 -or $control.status -cne 'pass') {
            throw 'Comparable native model control did not pass; GUI first chat was not attempted.'
        }
        # Reset the server process to keep long-control KV cache out of first chat.
        $null = Run-Model 'teardown'
        $fresh = Run-Model 'preflight'
        if (-not $fresh.server_pid -or $fresh.server_pid -eq $provider.server_pid -or
            $fresh.model_id -cne $Model -or $fresh.port -ne $provider.port) {
            throw 'Alternate model did not restart in a fresh server process on its isolated port.'
        }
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
    if ($Driver -eq 'visual') {
        Run-VisualFirstChat
    } else {
        & (Join-Path $PSScriptRoot 'windows_first_chat.ps1') -ProcessId $app.Id -Exe $appExe `
            -Provider $provider.provider -Model $provider.model_id | Tee-Object -FilePath $report -Append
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

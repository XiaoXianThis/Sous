# Hosted-only install; the separate UIA driver operates the exact native PID.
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

$app = $null
$provisioned = $false
$cleaned = $true
try {
    Record "candidate=$env:GITHUB_SHA"
    Record ('setup_sha256=' + (Get-FileHash -LiteralPath $setupPath -Algorithm SHA256).Hash.ToLowerInvariant())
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
    & (Join-Path $PSScriptRoot 'windows_first_chat.ps1') -ProcessId $app.Id -Exe $appExe `
        -Provider $provider.provider -Model $provider.model_id | Tee-Object -FilePath $report -Append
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

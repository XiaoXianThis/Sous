# Guarded native first-chat QA for an ALREADY running scratch app.
# UIA patterns only: no focus changes, no keystrokes, no product state writes,
# no launch, no process lookup by name, and no simulated success.
param(
    [Parameter(Mandatory)][int]$ProcessId,
    [Parameter(Mandatory)][string]$Exe,
    [string]$Provider = 'llama-qa',
    [string]$Model = 'qwen3-1.7b',
    [ValidateRange(5,300)][int]$SettingsTimeoutSeconds = 45,
    [ValidateRange(10,1800)][int]$ReplyTimeoutSeconds = 240,
    [ValidateRange(100,5000)][int]$PollMilliseconds = 500
)
$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)
$OutputEncoding = [Text.UTF8Encoding]::new($false)

# Fixed synthetic instruction and marker. The assertion below requires a NEW
# node whose exact name is the marker, so the instruction text itself (and the
# user bubble echoing it) can never satisfy the result.
$script:Instruction = 'Reply with exactly QA_WIN_LOCAL_OK.'
$script:Marker = 'QA_WIN_LOCAL_OK'
$script:Helpers = [ordered]@{
    uia = Join-Path $PSScriptRoot 'windows_ui.ps1'
    msaa = Join-Path $PSScriptRoot 'windows_msaa.ps1'
}
$script:Backend = 'uia'
$script:TreeShapes = [ordered]@{}
$script:ShellExe = Join-Path $env:SystemRoot 'System32/WindowsPowerShell/v1.0/powershell.exe'
$script:TreePolls = 0
$script:BaselineNames = @()
$script:Evidence = [ordered]@{
    localOmpRadioSelected = $false
    providerFilled = $false
    modelFilled = $false
    privacyAccepted = $false
    saveInvoked = $false
    settingsCleared = $false
    supervisorVisible = $false
    composerFound = $false
    instructionFilled = $false
    sendInvoked = $false
    markerNodeCount = 0
    treePolls = 0
    backend = $null
    treeShape = $script:TreeShapes
}

# Chinese accessibility labels are built from code points so this script stays
# ASCII-only and behaves identically under Windows PowerShell 5.1 and PowerShell 7.
function ConvertFrom-CodePoints {
    param([int[]]$CodePoints)
    -join [char[]]$CodePoints
}
$script:LocalOmpLabel = ConvertFrom-CodePoints 0x4F7F,0x7528,0x672C,0x673A,0x20,0x4F,0x4D,0x50,0x20,0x914D,0x7F6E
$script:ProviderLabel = ConvertFrom-CodePoints 0x6A21,0x578B,0x670D,0x52A1,0x63D0,0x4F9B,0x65B9
$script:ModelLabel = ConvertFrom-CodePoints 0x6A21,0x578B,0x540D,0x79F0
$script:PrivacyLabel = ConvertFrom-CodePoints 0x6211,0x5DF2,0x4E86,0x89E3,0x5E76,0x540C,0x610F,0x4E0A,0x8FF0,0x6570,0x636E,0x8FB9,0x754C
$script:SaveLabel = ConvertFrom-CodePoints 0x4FDD,0x5B58,0x914D,0x7F6E
$script:SupervisorLabel = ConvertFrom-CodePoints 0x4E3B,0x7BA1
$script:ComposerHint = ConvertFrom-CodePoints 0x53D1,0x6D88,0x606F,0x2026
$script:SendLabel = ConvertFrom-CodePoints 0x53D1,0x9001

function Complete-Run {
    param(
        [Parameter(Mandatory)][ValidateSet('ok','skip','fail')][string]$Status,
        [Parameter(Mandatory)][string]$Phase,
        [Parameter(Mandatory)][string]$Reason
    )
    $script:Evidence.treePolls = $script:TreePolls
    $receipt = [ordered]@{
        schema = 'bot-workspace/windows-first-chat/v1'
        status = $Status
        phase = $Phase
        reason = $Reason
        provider = $Provider
        model = $Model
        marker = $script:Marker
        instruction = $script:Instruction
        evidence = $script:Evidence
    }
    $receipt | ConvertTo-Json -Depth 6 -Compress | Write-Output
    if ($Status -ne 'ok') {
        throw ("windows_first_chat: {0} at {1}: {2}" -f $Status, $Phase, $Reason)
    }
    exit 0
}

# Every child call re-runs the helper's PID/exe/window-owner guard.
function Invoke-QaHelper {
    param(
        [Parameter(Mandatory)][ValidateSet('Tree','Invoke','Fill')][string]$Action,
        [string]$Name,
        [AllowEmptyString()][string]$Text
    )
    $argList = @(
        '-NoProfile', '-NonInteractive', '-ExecutionPolicy', 'Bypass',
        '-File', $script:Helpers[$script:Backend],
        '-ProcessId', [string]$ProcessId,
        '-Exe', $Exe,
        '-Action', $Action
    )
    if ($PSBoundParameters.ContainsKey('Name')) { $argList += @('-Name', $Name) }
    if ($PSBoundParameters.ContainsKey('Text')) { $argList += @('-Text', $Text) }
    $previous = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try {
        $lines = @(& $script:ShellExe @argList 2>&1 | ForEach-Object { $_.ToString() })
        $exitCode = $LASTEXITCODE
    } finally {
        $ErrorActionPreference = $previous
    }
    if ($Action -ne 'Tree') { return ($exitCode -eq 0) }
    if ($exitCode -ne 0 -or $lines.Count -eq 0) { return $null }
    try {
        $parsed = ($lines -join "`n") | ConvertFrom-Json
    } catch {
        return $null
    }
    if ($null -eq $parsed) { return @() }
    $nodes = @($parsed)
    $roles = [ordered]@{}
    foreach ($kind in @('RadioButton', 'CheckBox', 'Edit', 'Button', 'Text')) {
        $roles[$kind] = @($nodes | Where-Object { $_.role -ceq "ControlType.$kind" }).Count
    }
    $shape = [ordered]@{
        nodes = $nodes.Count
        roles = $roles
        localOmpLabel = @($nodes | Where-Object { $_.name -is [string] -and $_.name.Contains($script:LocalOmpLabel) }).Count
        providerLabel = @($nodes | Where-Object { $_.name -is [string] -and $_.name.Contains($script:ProviderLabel) }).Count
    }
    $recorded = $script:TreeShapes[$script:Backend]
    if (-not $recorded -or $shape.nodes -ge $recorded.nodes) { $script:TreeShapes[$script:Backend] = $shape }
    if ($parsed -is [System.Array]) { return @($parsed) }
    return @($parsed)
}

function Find-QaNode {
    param(
        [Parameter(Mandatory)][array]$Nodes,
        [Parameter(Mandatory)][string]$Contains,
        [string]$RolePart,
        [switch]$RequireEnabled
    )
    $hits = @($Nodes | Where-Object {
        $nameOk = ($null -ne $_) -and ($_.name -is [string]) -and $_.name.Contains($Contains)
        $roleOk = (-not $RolePart) -or (($_.role -is [string]) -and $_.role.Contains($RolePart))
        $enabledOk = (-not $RequireEnabled) -or [bool]$_.enabled
        $nameOk -and $roleOk -and $enabledOk
    })
    if ($hits.Count -eq 1) { return $hits[0] }
    return $null
}

function Test-QaNodeExists {
    param(
        [Parameter(Mandatory)][array]$Nodes,
        [Parameter(Mandatory)][string]$Contains
    )
    $hits = @($Nodes | Where-Object { ($null -ne $_) -and ($_.name -is [string]) -and $_.name.Contains($Contains) })
    return ($hits.Count -ge 1)
}

# The composer hint may be exposed as the Edit name or only as its help text;
# accept a unique enabled Edit as the fallback, never a guessed coordinate.
function Find-QaComposer {
    param([Parameter(Mandatory)][array]$Nodes)
    $input = Find-QaNode -Nodes $Nodes -Contains $script:ComposerHint -RolePart 'Edit'
    if ($input) { return $input }
    $edits = @($Nodes | Where-Object { ($_.role -is [string]) -and $_.role.Contains('Edit') -and $_.enabled })
    if ($edits.Count -eq 1) { return $edits[0] }
    return $null
}

function Wait-QaTree {
    param(
        [Parameter(Mandatory)][int]$TimeoutSeconds,
        [Parameter(Mandatory)][scriptblock]$Predicate
    )
    $deadline = [DateTime]::UtcNow.AddSeconds($TimeoutSeconds)
    do {
        $nodes = Invoke-QaHelper -Action Tree
        $script:TreePolls++
        if ($null -ne $nodes -and @($nodes).Count -gt 0) {
            $result = & $Predicate @($nodes)
            if ($null -ne $result) { return $result }
        }
        if ([DateTime]::UtcNow -ge $deadline) { break }
        Start-Sleep -Milliseconds $PollMilliseconds
    } while ($true)
    return $null
}

# Fail closed before any UIA work: exact PID/exe and a visible window.
if (-not (Test-Path -LiteralPath $script:ShellExe -PathType Leaf) -or
    @($script:Helpers.Values | Where-Object { -not (Test-Path -LiteralPath $_ -PathType Leaf) }).Count -gt 0) {
    throw 'QA helper or current PowerShell executable is unavailable.'
}
if ($Provider -notmatch '^[\x21-\x7E]{1,120}$' -or $Model -notmatch '^[\x21-\x7E]{1,120}$') {
    throw 'Provider and model must be printable ASCII identifiers.'
}
$target = Get-Process -Id $ProcessId -ErrorAction Stop
if ($target.Path -ne (Get-Item -LiteralPath $Exe -ErrorAction Stop).FullName) {
    throw 'PID does not match the specified scratch executable.'
}
if ($target.MainWindowHandle -eq [IntPtr]::Zero) {
    throw 'Scratch PID has no visible main window.'
}

# Settings: local OMP source, provider/model, privacy acknowledgement, save.
$radio = $null
$discoverRadio = {
    param($nodes)
    Find-QaNode -Nodes $nodes -Contains $script:LocalOmpLabel -RolePart 'RadioButton'
}
$perBackend = [Math]::Max(3, [Math]::Ceiling($SettingsTimeoutSeconds / $script:Helpers.Count))
foreach ($backend in $script:Helpers.Keys) {
    $script:Backend = $backend
    $radio = Wait-QaTree $perBackend $discoverRadio
    if ($radio) {
        $script:Evidence.backend = $backend
        break
    }
}
if (-not $radio) { Complete-Run skip settings SETTINGS_NOT_VISIBLE }
if (-not (Invoke-QaHelper -Action Invoke -Name $radio.name)) {
    Complete-Run skip settings RADIO_SELECT_FAILED
}
$selected = Wait-QaTree 5 {
    param($nodes)
    $hit = Find-QaNode -Nodes $nodes -Contains $script:LocalOmpLabel -RolePart 'RadioButton'
    if ($hit -and (($hit.selected -eq $true) -or ([string]$hit.toggleState -eq 'On'))) { return $true }
    return $null
}
if (-not $selected) { Complete-Run skip settings RADIO_NOT_SELECTED }
$script:Evidence.localOmpRadioSelected = $true

$settingsTree = Invoke-QaHelper -Action Tree
if ($null -eq $settingsTree) { Complete-Run skip settings SETTINGS_TREE_UNAVAILABLE }
$providerNode = Find-QaNode -Nodes $settingsTree -Contains $script:ProviderLabel -RolePart 'Edit'
$modelNode = Find-QaNode -Nodes $settingsTree -Contains $script:ModelLabel -RolePart 'Edit'
if (-not $providerNode -or -not $modelNode) { Complete-Run skip settings SETTINGS_FIELDS_NOT_FOUND }
if (-not (Invoke-QaHelper -Action Fill -Name $providerNode.name -Text $Provider)) {
    Complete-Run skip settings PROVIDER_FILL_FAILED
}
$script:Evidence.providerFilled = $true
if (-not (Invoke-QaHelper -Action Fill -Name $modelNode.name -Text $Model)) {
    Complete-Run skip settings MODEL_FILL_FAILED
}
$script:Evidence.modelFilled = $true

$privacyNode = Find-QaNode -Nodes $settingsTree -Contains $script:PrivacyLabel -RolePart 'CheckBox'
if (-not $privacyNode) { Complete-Run skip settings PRIVACY_NOT_FOUND }
if ([string]$privacyNode.toggleState -ne 'On') {
    if (-not (Invoke-QaHelper -Action Invoke -Name $privacyNode.name)) {
        Complete-Run skip settings PRIVACY_TOGGLE_FAILED
    }
}
$privacyOk = Wait-QaTree 5 {
    param($nodes)
    $hit = Find-QaNode -Nodes $nodes -Contains $script:PrivacyLabel -RolePart 'CheckBox'
    if ($hit -and [string]$hit.toggleState -eq 'On') { return $true }
    return $null
}
if (-not $privacyOk) { Complete-Run skip settings PRIVACY_NOT_ACCEPTED }
$script:Evidence.privacyAccepted = $true

$saveTree = Invoke-QaHelper -Action Tree
$saveNode = Find-QaNode -Nodes $saveTree -Contains $script:SaveLabel -RolePart 'Button'
if (-not $saveNode) { Complete-Run skip settings SAVE_NOT_FOUND }
if (-not (Invoke-QaHelper -Action Invoke -Name $saveNode.name)) {
    Complete-Run skip settings SAVE_INVOKE_FAILED
}
$script:Evidence.saveInvoked = $true
$cleared = Wait-QaTree $SettingsTimeoutSeconds {
    param($nodes)
    $stillSettings =
        [bool](Find-QaNode -Nodes $nodes -Contains $script:ProviderLabel -RolePart 'Edit') -or
        [bool](Find-QaNode -Nodes $nodes -Contains $script:LocalOmpLabel -RolePart 'RadioButton')
    if (-not $stillSettings) { return $true }
    return $null
}
if (-not $cleared) { Complete-Run fail settings SETTINGS_NOT_CLEARED }
$script:Evidence.settingsCleared = $true

# Wait for the supervisor chat and an editable composer before sending.
$composer = Wait-QaTree $SettingsTimeoutSeconds {
    param($nodes)
    $supervisor = Test-QaNodeExists -Nodes $nodes -Contains $script:SupervisorLabel
    $input = Find-QaComposer -Nodes $nodes
    if ($supervisor -and $input) { return $input }
    return $null
}
if (-not $composer) { Complete-Run skip supervisor SUPERVISOR_OR_INPUT_NOT_VISIBLE }
$script:Evidence.supervisorVisible = $true
$script:Evidence.composerFound = $true

if (-not (Invoke-QaHelper -Action Fill -Name $composer.name -Text $script:Instruction)) {
    Complete-Run skip composer INPUT_FILL_FAILED
}
$script:Evidence.instructionFilled = $true

# Baseline is taken WITH the instruction present and before send: a node that
# was already there (including the user's own prompt) can never count as reply.
$baseline = Invoke-QaHelper -Action Tree
if ($null -eq $baseline) { Complete-Run skip composer BASELINE_TREE_UNAVAILABLE }
$script:BaselineNames = @($baseline | Where-Object { $_.name -is [string] } | ForEach-Object { $_.name.Trim() })
$sendNode = Find-QaNode -Nodes $baseline -Contains $script:SendLabel -RolePart 'Button'
if (-not $sendNode -or -not $sendNode.enabled) { Complete-Run skip composer SEND_NOT_READY }
if (-not (Invoke-QaHelper -Action Invoke -Name $sendNode.name)) {
    Complete-Run skip composer SEND_INVOKE_FAILED
}
$script:Evidence.sendInvoked = $true

$markerCount = Wait-QaTree $ReplyTimeoutSeconds {
    param($nodes)
    $fresh = @($nodes | Where-Object {
        $nameOk = ($_.name -is [string]) -and ($_.name.Trim() -ceq $script:Marker)
        $roleOk = ($_.role -is [string]) -and ($_.role -ne 'ControlType.Edit')
        $newOk = ($script:BaselineNames -cnotcontains $_.name.Trim())
        $nameOk -and $roleOk -and $newOk
    })
    if ($fresh.Count -gt 0) { return $fresh.Count }
    return $null
}
if (-not $markerCount) { Complete-Run fail reply MARKER_NOT_OBSERVED }
$script:Evidence.markerNodeCount = [int]$markerCount
Complete-Run ok reply MARKER_OBSERVED

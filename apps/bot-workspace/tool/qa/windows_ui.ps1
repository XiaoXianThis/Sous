# Operates real Windows accessibility controls, never Flutter internals.
param(
    [Parameter(Mandatory)][int]$ProcessId,
    [Parameter(Mandatory)][string]$Exe,
    [Parameter(Mandatory)][ValidateSet('Tree','Invoke','Fill','Close')][string]$Action,
    [string]$Name,
    [string]$Text,
    [Int64]$WindowHandle = 0
)
$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)
Add-Type -AssemblyName UIAutomationClient, UIAutomationTypes
Add-Type @'
using System;
using System.Runtime.InteropServices;
public static class QaWindow {
    [DllImport("user32.dll")] public static extern uint GetWindowThreadProcessId(IntPtr h, out uint pid);
    [DllImport("user32.dll")] public static extern bool PostMessage(IntPtr h, uint message, IntPtr w, IntPtr l);
}
'@

$process = Get-Process -Id $ProcessId
$expected = (Get-Item -LiteralPath $Exe).FullName
if ($process.Path -ne $expected) { throw 'PID does not match the specified QA executable.' }
if ($WindowHandle -eq 0) { $WindowHandle = $process.MainWindowHandle.ToInt64() }
if ($WindowHandle -eq 0) { throw 'QA PID has no visible main window.' }
$handle = [IntPtr]$WindowHandle
[uint32]$windowOwner = 0
[void][QaWindow]::GetWindowThreadProcessId($handle, [ref]$windowOwner)
if ($windowOwner -ne $ProcessId) { throw 'Window is not owned by the specified QA PID.' }

if ($Action -eq 'Close') {
    if (-not [QaWindow]::PostMessage($handle, 0x0010, [IntPtr]::Zero, [IntPtr]::Zero)) {
        throw 'Windows did not deliver close to the QA window.'
    }
    return
}

$root = [System.Windows.Automation.AutomationElement]::FromHandle($handle)
$condition = [System.Windows.Automation.Condition]::TrueCondition
$children = @($root.FindAll([System.Windows.Automation.TreeScope]::Descendants, $condition) |
    Where-Object { $_.Current.ProcessId -eq $ProcessId -and -not $_.Current.IsOffscreen })
if ($Action -eq 'Tree') {
    $children | ForEach-Object {
        $toggleState = $null
        $selected = $null
        $toggle = $null
        $selection = $null
        try {
            if ($_.TryGetCurrentPattern([System.Windows.Automation.TogglePattern]::Pattern, [ref]$toggle)) {
                $toggleState = $toggle.Current.ToggleState.ToString()
            }
            if ($_.TryGetCurrentPattern([System.Windows.Automation.SelectionItemPattern]::Pattern, [ref]$selection)) {
                $selected = $selection.Current.IsSelected
            }
        } catch {
            # Pattern inspection is advisory; the caller treats missing state as unverified.
        }
        [PSCustomObject]@{
            name = $_.Current.Name
            role = $_.Current.ControlType.ProgrammaticName
            enabled = $_.Current.IsEnabled
            toggleState = $toggleState
            selected = $selected
            patterns = @($_.GetSupportedPatterns() | ForEach-Object { $_.ProgrammaticName })
        }
    } | ConvertTo-Json -Depth 4
    return
}
if (-not $Name) { throw 'Specify the exact visible accessibility name.' }
$matches = @($children | Where-Object { $_.Current.Name -ceq $Name -and $_.Current.IsEnabled })
if ($matches.Count -ne 1) { throw "Expected one visible enabled control, found $($matches.Count)." }
$control = $matches[0]
if ($Action -eq 'Invoke') {
    $patternId = [System.Windows.Automation.InvokePattern]::Pattern
    $pattern = $null
    if ($control.TryGetCurrentPattern($patternId, [ref]$pattern)) {
        $pattern.Invoke()
    } elseif ($control.TryGetCurrentPattern([System.Windows.Automation.SelectionItemPattern]::Pattern, [ref]$pattern)) {
        $pattern.Select()
    } elseif ($control.TryGetCurrentPattern([System.Windows.Automation.TogglePattern]::Pattern, [ref]$pattern)) {
        $pattern.Toggle()
    } else {
        throw 'Control has no invoke, selection or toggle action; operate it manually.'
    }
} else {
    $patternId = [System.Windows.Automation.ValuePattern]::Pattern
    $pattern = $null
    if (-not $control.TryGetCurrentPattern($patternId, [ref]$pattern) -or $pattern.Current.IsReadOnly) {
        throw 'Control does not expose an editable value.'
    }
    if ($control.Current.IsPassword) { throw 'Enter model credentials manually; never pass them to a QA script.' }
    $pattern.SetValue($Text)
}

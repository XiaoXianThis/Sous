# MSAA fallback with the windows_ui.ps1 invocation contract.
# Uses only AccessibleObjectFromWindow(OBJID_CLIENT) + IAccessible traversal;
# no focus changes, no SendKeys, no process-name lookup, no product state writes.
param(
    [Parameter(Mandatory)][int]$ProcessId,
    [Parameter(Mandatory)][string]$Exe,
    [Parameter(Mandatory)][ValidateSet('Tree','Invoke','Fill')][string]$Action,
    [string]$Name,
    [string]$Text,
    [Int64]$WindowHandle = 0
)
$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)
Add-Type -AssemblyName Accessibility
Add-Type -TypeDefinition @'
using System;
using System.Collections.Generic;
using System.Runtime.InteropServices;
using Accessibility;

public static class MsaaQa
{
    const uint OBJID_CLIENT = 0xFFFFFFFC;
    static readonly Guid IID_IAccessible = new Guid("618736E0-3C3D-11CF-810C-00AA00389B71");

    const uint STATE_UNAVAILABLE = 0x00000001;
    const uint STATE_SELECTED    = 0x00000002;
    const uint STATE_CHECKED     = 0x00000010;
    const uint STATE_READONLY    = 0x00000040;
    const uint STATE_INVISIBLE   = 0x00008000;
    const uint STATE_OFFSCREEN   = 0x00010000;
    const uint STATE_PROTECTED   = 0x40000000;

    [DllImport("oleacc.dll")]
    static extern int AccessibleObjectFromWindow(IntPtr hwnd, uint objectId, ref Guid riid,
        [MarshalAs(UnmanagedType.Interface)] out IAccessible acc);

    [DllImport("oleacc.dll", PreserveSig = false)]
    static extern void AccessibleChildren(
        [MarshalAs(UnmanagedType.Interface)] IAccessible container,
        int childStart, int childCount,
        [Out, MarshalAs(UnmanagedType.LPArray, ArraySubType = UnmanagedType.Struct)] object[] children,
        out int obtained);

    public class Node
    {
        public string name, role, toggleState;
        public bool enabled, visible, isReadOnly, isPassword;
        public bool? selected;
        public string[] patterns;
        public IAccessible acc;
        public object childId;
    }

    public static IAccessible Root(IntPtr hwnd)
    {
        IAccessible acc = null;
        Guid iid = IID_IAccessible;
        if (AccessibleObjectFromWindow(hwnd, OBJID_CLIENT, ref iid, out acc) != 0) return null;
        return acc;
    }

    static uint RoleNumber(object role)
    {
        if (role is int) return (uint)(int)role;
        if (role is uint) return (uint)role;
        uint parsed;
        if (uint.TryParse(Convert.ToString(role), out parsed)) return parsed;
        return 0;
    }

    static string RoleName(object role)
    {
        switch (RoleNumber(role))
        {
            case 0x00000009: return "ControlType.Window";
            case 0x0000000A: return "ControlType.Pane";
            case 0x0000000F: return "ControlType.Document";
            case 0x00000010: return "ControlType.Pane";
            case 0x00000012: return "ControlType.Window";
            case 0x00000014: return "ControlType.Group";
            case 0x00000021: return "ControlType.List";
            case 0x00000022: return "ControlType.ListItem";
            case 0x00000024: return "ControlType.TreeItem";
            case 0x00000029: return "ControlType.Text";
            case 0x0000002A: return "ControlType.Edit";
            case 0x0000002B: return "ControlType.Button";
            case 0x0000002C: return "ControlType.CheckBox";
            case 0x0000002D: return "ControlType.RadioButton";
            case 0x0000002E: return "ControlType.ComboBox";
            case 0x0000002F: return "ControlType.ComboBox";
            default: return "ControlType.Custom";
        }
    }

    static uint State(IAccessible acc, object id)
    {
        object value = null;
        try { value = acc.get_accState(id); } catch { return 0; }
        if (value is int) return (uint)(int)value;
        if (value is uint) return (uint)value;
        uint parsed;
        return uint.TryParse(Convert.ToString(value), out parsed) ? parsed : 0;
    }

    static Node Describe(IAccessible acc, object id)
    {
        Node n = new Node { acc = acc, childId = id, patterns = new string[0] };
        try { n.name = acc.get_accName(id) ?? ""; } catch { n.name = ""; }
        object role = null;
        try { role = acc.get_accRole(id); } catch { }
        n.role = RoleName(role);
        uint state = State(acc, id);
        n.enabled = (state & STATE_UNAVAILABLE) == 0;
        n.visible = (state & (STATE_INVISIBLE | STATE_OFFSCREEN)) == 0;
        n.isReadOnly = (state & STATE_READONLY) != 0;
        n.isPassword = (state & STATE_PROTECTED) != 0;
        if (n.role == "ControlType.CheckBox" || n.role == "ControlType.RadioButton")
            n.toggleState = (state & (STATE_CHECKED | STATE_SELECTED)) != 0 ? "On" : "Off";
        if (n.role == "ControlType.RadioButton" || n.role == "ControlType.ListItem" || n.role == "ControlType.TreeItem")
            n.selected = (state & STATE_SELECTED) != 0;

        List<string> patterns = new List<string>();
        if (n.role == "ControlType.Edit" && !n.isReadOnly && !n.isPassword) patterns.Add("ValuePattern");
        if (n.role == "ControlType.Button") patterns.Add("InvokePattern");
        if (n.role == "ControlType.CheckBox") { patterns.Add("InvokePattern"); patterns.Add("TogglePattern"); }
        if (n.role == "ControlType.RadioButton") { patterns.Add("InvokePattern"); patterns.Add("SelectionItemPattern"); }
        n.patterns = patterns.ToArray();
        return n;
    }

    static void Walk(IAccessible acc, object id, int depth, int maxNodes, int maxDepth, List<Node> found)
    {
        if (depth > maxDepth || found.Count >= maxNodes) return;
        Node node = Describe(acc, id);
        if (node.visible && (node.name.Length > 0 || node.role != "ControlType.Custom")) found.Add(node);
        int count = 0;
        try { count = acc.accChildCount; } catch { }
        if (count <= 0 || depth >= maxDepth || found.Count >= maxNodes) return;
        object[] children = new object[count];
        int obtained = 0;
        try { AccessibleChildren(acc, 0, count, children, out obtained); } catch { return; }
        for (int i = 0; i < obtained && found.Count < maxNodes; i++)
        {
            IAccessible child = null;
            object childId = 0;
            try
            {
                IAccessible direct = children[i] as IAccessible;
                if (direct != null) child = direct;
                else
                {
                    childId = Convert.ToInt32(children[i]);
                    child = acc.get_accChild(childId) as IAccessible;
                }
            }
            catch { continue; }
            if (child != null) Walk(child, childId, depth + 1, maxNodes, maxDepth, found);
        }
    }

    public static List<Node> Collect(IntPtr hwnd, int maxNodes, int maxDepth)
    {
        List<Node> found = new List<Node>();
        IAccessible root = Root(hwnd);
        if (root != null) Walk(root, 0, 0, maxNodes, maxDepth, found);
        return found;
    }

    public static void Invoke(Node node)
    {
        try
        {
            string action = node.acc.get_accDefaultAction(node.childId);
            if (string.IsNullOrEmpty(action)) throw new InvalidOperationException("MSAA default action unavailable.");
            node.acc.accDoDefaultAction(node.childId);
        }
        catch (InvalidOperationException) { throw; }
        catch (Exception) { throw new InvalidOperationException("MSAA default action failed."); }
    }

    public static void SetValue(Node node, string text)
    {
        if (node.isPassword) throw new InvalidOperationException("MSAA control is password protected.");
        if (node.isReadOnly) throw new InvalidOperationException("MSAA control is read-only.");
        string wanted = text ?? "";
        try { node.acc.set_accValue(node.childId, wanted); }
        catch (Exception) { throw new InvalidOperationException("MSAA value write failed."); }
        string readback = null;
        try { readback = node.acc.get_accValue(node.childId); } catch { }
        if (!string.Equals(readback, wanted, StringComparison.Ordinal))
            throw new InvalidOperationException("MSAA value did not accept the requested text.");
    }
}
'@ -ReferencedAssemblies ([Accessibility.IAccessible].Assembly.Location)
Add-Type @'
using System;
using System.Runtime.InteropServices;
public static class QaWindow {
    [DllImport("user32.dll")] public static extern uint GetWindowThreadProcessId(IntPtr h, out uint pid);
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

$nodes = @([MsaaQa]::Collect($handle, 2000, 40))
if ($Action -eq 'Tree') {
    $nodes | ForEach-Object {
        [PSCustomObject]@{
            name = $_.name
            role = $_.role
            enabled = $_.enabled
            toggleState = $_.toggleState
            selected = $_.selected
            patterns = @($_.patterns)
        }
    } | ConvertTo-Json -Depth 4
    return
}
if (-not $Name) { throw 'Specify the exact visible accessibility name.' }
$matches = @($nodes | Where-Object { $_.visible -and $_.enabled -and $_.name -ceq $Name })
if ($matches.Count -ne 1) { throw "Expected one visible enabled control, found $($matches.Count)." }
$control = $matches[0]
if ($Action -eq 'Invoke') {
    if (@($control.patterns | Where-Object { $_ -in @('InvokePattern','TogglePattern','SelectionItemPattern') }).Count -eq 0) {
        throw 'Control has no supported MSAA default action.'
    }
    [MsaaQa]::Invoke($control)
} else {
    if (@($control.patterns) -notcontains 'ValuePattern') { throw 'Control does not expose an editable MSAA value.' }
    [MsaaQa]::SetValue($control, $Text)
}

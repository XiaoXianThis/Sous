#Requires -Version 5.1
# bot-workspace manual GUI E2E: no-Git directory snapshot / compare / check helper (Windows).
# Same positional CLI and manifest format as snapshot.sh. Never calls git.
#   powershell -NoProfile -File snapshot.ps1 snapshot <dir> <manifest> [--dirs] [--all]
#   powershell -NoProfile -File snapshot.ps1 compare <a> <b> [<expect>]
#   powershell -NoProfile -File snapshot.ps1 check <expect> <dir>

param([Parameter(ValueFromRemainingArguments = $true)][object[]]$All)

$ErrorActionPreference = 'Stop'
$HEADER = '# bw-e2e-snapshot-v1'
$ZERO = '0' * 64
$NOISE = @('.ds_store', 'thumbs.db', 'desktop.ini')

function Fail([string]$Message) { Write-Error $Message; exit 2 }

function Resolve-Root([string]$Path) {
  if (-not (Test-Path -LiteralPath $Path -PathType Container)) { Fail "not a directory: $Path" }
  return ((Resolve-Path -LiteralPath $Path).ProviderPath.TrimEnd([char]'\', [char]'/'))
}

function Assert-Outside([string]$Root, [string]$OutPath) {
  $full = [IO.Path]::GetFullPath($OutPath)
  $dir = [IO.Path]::GetDirectoryName($full)
  if ($dir.Equals($Root, [StringComparison]::OrdinalIgnoreCase) -or
      $dir.StartsWith($Root + [IO.Path]::DirectorySeparatorChar, [StringComparison]::OrdinalIgnoreCase)) {
    Fail 'manifest must be outside target dir'
  }
  return $full
}

# Returns path<TAB>TYPE<TAB>hash records, sorted by path with ordinal comparison.
# Refuses reparse points instead of following them.
function Get-Records([string]$Root, [bool]$Dirs, [bool]$ShowAll) {
  $rows = New-Object 'System.Collections.Generic.List[string]'
  if ($Dirs) { $rows.Add(".`tD`t$ZERO") }
  foreach ($item in (Get-ChildItem -LiteralPath $Root -Recurse -Force)) {
    $rel = $item.FullName.Substring($Root.Length).TrimStart([char]'\', [char]'/').Replace('\', '/')
    if ([string]::IsNullOrEmpty($rel)) { continue }
    if (-not $ShowAll -and $NOISE -contains $item.Name.ToLowerInvariant()) { continue }
    if (($item.Attributes -band [IO.FileAttributes]::ReparsePoint) -ne 0) {
      Fail "symlink/reparse point not supported (refuse to follow): $rel"
    }
    if ($item.PSIsContainer) {
      if ($Dirs) { $rows.Add("$rel`tD`t$ZERO") }
    } else {
      $hash = (Get-FileHash -Algorithm SHA256 -LiteralPath $item.FullName).Hash.ToLowerInvariant()
      $rows.Add("$rel`tF`t$hash")
    }
  }
  $arr = $rows.ToArray()
  [Array]::Sort($arr, [StringComparer]::Ordinal)
  return $arr
}

function Write-Manifest([string[]]$Rows, [string]$OutPath) {
  $content = @($HEADER) + $Rows
  $text = [string]::Join("`n", $content) + "`n"
  [IO.File]::WriteAllText($OutPath, $text, (New-Object Text.UTF8Encoding($false)))
}

function Read-Map([string]$Path) {
  if (-not (Test-Path -LiteralPath $Path -PathType Leaf)) { Fail "missing manifest: $Path" }
  $map = New-Object 'System.Collections.Generic.Dictionary[string,string]' ([StringComparer]::Ordinal)
  foreach ($line in [IO.File]::ReadAllLines($Path)) {
    if ([string]::IsNullOrEmpty($line) -or $line.StartsWith('#')) { continue }
    $parts = $line -split "`t"
    if ($parts.Count -lt 3) { Fail "bad manifest line: $line" }
    $map[$parts[0]] = "$($parts[1])`t$($parts[2])"
  }
  return $map
}

function Get-SortedKeys($Map, $Other = $null) {
  $set = New-Object 'System.Collections.Generic.HashSet[string]' ([StringComparer]::Ordinal)
  foreach ($key in $Map.Keys) { [void]$set.Add($key) }
  if ($null -ne $Other) { foreach ($key in $Other.Keys) { [void]$set.Add($key) } }
  $keys = @()
  foreach ($key in $set) { $keys += $key }
  [Array]::Sort($keys, [StringComparer]::Ordinal)
  return $keys
}

$cmd = if ($All.Count -gt 0) { [string]$All[0] } else { '' }
$rest = @($All | Select-Object -Skip 1)

switch ($cmd) {
  'snapshot' {
    $dir = $null; $out = $null; $wantDirs = $false; $showAll = $false; $pos = 0
    for ($i = 0; $i -lt $rest.Count; $i++) {
      $a = [string]$rest[$i]
      switch -Regex ($a) {
        '^--dirs$' { $wantDirs = $true }
        '^--all$' { $showAll = $true }
        '^-[^-]' { Fail "snapshot: unknown option $a" }
        default {
          if ($pos -eq 0) { $dir = $a; $pos = 1 }
          elseif ($pos -eq 1) { $out = $a; $pos = 2 }
          else { Fail 'snapshot: too many args' }
        }
      }
    }
    if (-not $dir) { Fail 'snapshot: missing <dir>' }
    if (-not $out) { Fail 'snapshot: missing <manifest>' }
    $root = Resolve-Root $dir
    $full = Assert-Outside $root $out
    $rows = Get-Records $root $wantDirs $showAll
    Write-Manifest -Rows $rows -OutPath $full
    Write-Output ("snapshot: {0} ({1} entries)" -f $full, @($rows).Count)
    exit 0
  }
  'compare' {
    $aPath = $null; $bPath = $null; $out = $null; $pos = 0
    for ($i = 0; $i -lt $rest.Count; $i++) {
      $a = [string]$rest[$i]
      if ($a.StartsWith('-') -and -not $a.StartsWith('--')) { Fail "compare: unknown option $a" }
      if ($pos -eq 0) { $aPath = $a; $pos = 1 }
      elseif ($pos -eq 1) { $bPath = $a; $pos = 2 }
      elseif ($pos -eq 2) { $out = $a; $pos = 3 }
      else { Fail 'compare: too many args' }
    }
    $A = Read-Map $aPath
    $B = Read-Map $bPath
    $diffs = New-Object 'System.Collections.Generic.List[string]'
    $expect = New-Object 'System.Collections.Generic.List[string]'
    foreach ($p in (Get-SortedKeys $A $B)) {
      $inA = $A.ContainsKey($p); $inB = $B.ContainsKey($p)
      if ($inA -and $inB) {
        if ($A[$p] -ceq $B[$p]) { continue }
        $diffs.Add("CHANGED  $p")
        $v = $B[$p].Split("`t"); $expect.Add("$p`t$($v[0])`t$($v[1])")
      } elseif ($inB) {
        $diffs.Add("ADDED  $p")
        $v = $B[$p].Split("`t"); $expect.Add("$p`t$($v[0])`t$($v[1])")
      } else {
        $diffs.Add("REMOVED  $p")
        $v = $A[$p].Split("`t"); $expect.Add("$p`tR`t$($v[1])")
      }
    }
    foreach ($line in $diffs) { Write-Output $line }
    if ($out) {
      Write-Manifest -Rows ([string[]]$expect.ToArray()) -OutPath ([IO.Path]::GetFullPath($out))
    }
    if ($diffs.Count -eq 0) { Write-Output 'PASS: manifests identical'; exit 0 }
    Write-Output ("FAIL: {0} differing path(s)" -f $diffs.Count)
    exit 1
  }
  'check' {
    $expectPath = $null; $dir = $null; $pos = 0
    for ($i = 0; $i -lt $rest.Count; $i++) {
      $a = [string]$rest[$i]
      if ($a.StartsWith('-') -and -not $a.StartsWith('--')) { Fail "check: unknown option $a" }
      if ($pos -eq 0) { $expectPath = $a; $pos = 1 }
      elseif ($pos -eq 1) { $dir = $a; $pos = 2 }
      else { Fail 'check: too many args' }
    }
    if (-not $expectPath) { Fail 'check: missing <expect>' }
    if (-not $dir) { Fail 'check: missing <dir>' }
    $root = Resolve-Root $dir
    $E = Read-Map $expectPath
    $tmp = [IO.Path]::Combine([IO.Path]::GetTempPath(), "bw-e2e-check-$([guid]::NewGuid().ToString('N')).txt")
    try {
      $curRows = Get-Records $root $true $false
      Write-Manifest -Rows $curRows -OutPath $tmp
      $C = Read-Map $tmp
      $fails = New-Object 'System.Collections.Generic.List[string]'
      foreach ($p in (Get-SortedKeys $E)) {
        $parts = $E[$p].Split("`t")
        $type = $parts[0]; $hash = $parts[1]
        if ($type -eq 'R') {
          if ($C.ContainsKey($p)) { $fails.Add("$p`: present (expected removed)") }
          continue
        }
        if (-not $C.ContainsKey($p)) { $fails.Add("$p`: missing"); continue }
        $v = $C[$p].Split("`t")
        if ($v[0] -cne $type -or $v[1] -cne $hash) { $fails.Add("$p`: mismatch ($($v[0])/$($v[1].Substring(0,12)) -> $type/$($hash.Substring(0,12)))") }
      }
    } finally {
      if (Test-Path -LiteralPath $tmp) { Remove-Item -LiteralPath $tmp -Force }
    }
    foreach ($line in $fails) { Write-Output "FAIL  $line" }
    if ($fails.Count -eq 0) { Write-Output 'PASS: all expected entries verified'; exit 0 }
    Write-Output ("FAIL: {0} expected entry(s) not satisfied" -f $fails.Count)
    exit 1
  }
  default { Fail 'usage: snapshot.ps1 <snapshot|compare|check> ... (see README.md)' }
}

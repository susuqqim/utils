<#
make-manifest.ps1 -- build latest.json + SHA256SUMS for a release directory.

ASCII only (PS 5.1 + PS 7 compatible).

Usage:
  powershell -NoProfile -File make-manifest.ps1 -Version 1.11.8 -Binary .\wb2api-core.exe
  powershell -NoProfile -File make-manifest.ps1 -Version 1.11.8 -Binary .\wb2api-core.exe ^
      -LinuxAmd64 .\wb2api-linux-amd64 -LinuxArm64 .\wb2api-linux-arm64 -Msi .\x.msi

Outputs:
  latest.json   -- version/sha256/size/urls (legacy Windows clients) + binaries map
                   for windows/amd64, linux/amd64, linux/arm64
  SHA256SUMS    -- "<sha256>  <asset_name>" for every artifact that was provided

Both are written as UTF-8 WITHOUT BOM and with LF line endings, so Chinese notes
survive PS 5.1 and PS 7 unchanged and `sha256sum -c` works on Linux.
#>
param(
  [Parameter(Mandatory=$true)][string]$Version,
  [Parameter(Mandatory=$true)][string]$Binary,
  [string]$RepoOwner  = 'susuqqim',
  [string]$RepoName   = 'utils',
  [string]$OutFile    = 'latest.json',
  # Optional: MSI package for in-app self-update (plan C: msiexec installs, MSI rolls back).
  [string]$Msi        = '',
  # Optional: Linux artifacts (static, CGO_ENABLED=0).
  [string]$LinuxAmd64 = '',
  [string]$LinuxArm64 = '',
  # Optional: release notes file (UTF-8), copied verbatim into latest.json "notes".
  [string]$NotesFile  = '',
  # Optional: SHA256SUMS location. Default: same directory as -OutFile.
  [string]$SumsFile   = ''
)
$ErrorActionPreference = 'Stop'

function Fail([string]$m) { Write-Host ('ERROR: ' + $m) -ForegroundColor Red; exit 1 }
# SHA256 via .NET, not Get-FileHash: PS 5.1 installs without the Utility module
# autoloaded (trimmed images, broken PSModulePath) have no Get-FileHash at all.
function Sha([string]$p) {
  $alg = [System.Security.Cryptography.SHA256]::Create()
  try {
    $fs = [System.IO.File]::OpenRead($p)
    try { $hash = $alg.ComputeHash($fs) } finally { $fs.Dispose() }
  } finally { $alg.Dispose() }
  $sb = New-Object System.Text.StringBuilder
  foreach ($byte in $hash) { [void]$sb.Append($byte.ToString('x2')) }
  return $sb.ToString()
}
function SizeOf([string]$p) { (Get-Item $p).Length }

$utf8NoBom = New-Object System.Text.UTF8Encoding($false)

# Published asset name for the Windows exe. The binary may live under a build name
# (release/native/wb2api-windows-amd64.exe) but is always published as wb2api-core.exe.
$winAsset = 'wb2api-core.exe'

$b  = (Resolve-Path $Binary).Path
$h  = Sha $b
$s  = SizeOf $b
$tag = 'v' + $Version
$rel = "https://github.com/$RepoOwner/$RepoName/releases/download/$tag/$winAsset"

$o = [ordered]@{
  version   = $Version
  sha256    = $h
  size      = $s
  urls      = @($rel)
  generated = (Get-Date).ToUniversalTime().ToString('o')
}

# Optional notes (raw UTF-8 text, no re-encoding).
if ($NotesFile) {
  if (-not (Test-Path $NotesFile)) { Fail ('notes file not found: ' + $NotesFile) }
  $notesPath = (Resolve-Path $NotesFile).Path
  $o.notes = [System.IO.File]::ReadAllText($notesPath, [System.Text.Encoding]::UTF8)
}

# Self-update block: the app downloads + verifies the MSI, then spawns msiexec.
if ($Msi) {
  $mp = (Resolve-Path $Msi).Path
  $mn = Split-Path $mp -Leaf
  $o.msi = [ordered]@{
    name   = $mn
    url    = "https://github.com/$RepoOwner/$RepoName/releases/download/$tag/$mn"
    sha256 = (Sha $mp)
    size   = (SizeOf $mp)
  }
}

# Per-platform binaries map (new); legacy Windows clients keep using the top-level fields.
$bins = [ordered]@{}
$bins['windows/amd64'] = [ordered]@{
  name   = $winAsset
  url    = $rel
  sha256 = $h
  size   = $s
}
$sumEntries = New-Object System.Collections.ArrayList
[void]$sumEntries.Add([ordered]@{ Name = $winAsset; Path = $b; Sha = $h })

if ($LinuxAmd64) {
  $lp = (Resolve-Path $LinuxAmd64).Path
  $ln = 'wb2api-linux-amd64'
  $lh = Sha $lp
  $bins['linux/amd64'] = [ordered]@{
    name   = $ln
    url    = "https://github.com/$RepoOwner/$RepoName/releases/download/$tag/$ln"
    sha256 = $lh
    size   = (SizeOf $lp)
  }
  [void]$sumEntries.Add([ordered]@{ Name = $ln; Path = $lp; Sha = $lh })
}
if ($LinuxArm64) {
  $lp = (Resolve-Path $LinuxArm64).Path
  $ln = 'wb2api-linux-arm64'
  $lh = Sha $lp
  $bins['linux/arm64'] = [ordered]@{
    name   = $ln
    url    = "https://github.com/$RepoOwner/$RepoName/releases/download/$tag/$ln"
    sha256 = $lh
    size   = (SizeOf $lp)
  }
  [void]$sumEntries.Add([ordered]@{ Name = $ln; Path = $lp; Sha = $lh })
}
if ($Msi) {
  [void]$sumEntries.Add([ordered]@{ Name = $o.msi.name; Path = (Resolve-Path $Msi).Path; Sha = $o.msi.sha256 })
}
$o.binaries = $bins

# --- resolve output paths ----------------------------------------------------
$outFull = $OutFile
if (-not [System.IO.Path]::IsPathRooted($outFull)) { $outFull = Join-Path (Get-Location).Path $outFull }
$outFull = [System.IO.Path]::GetFullPath($outFull)
$outDir  = Split-Path -Parent $outFull
if (-not (Test-Path $outDir)) { New-Item -ItemType Directory -Force -Path $outDir | Out-Null }

if ($SumsFile) {
  $sumsFull = $SumsFile
  if (-not [System.IO.Path]::IsPathRooted($sumsFull)) { $sumsFull = Join-Path (Get-Location).Path $sumsFull }
  $sumsFull = [System.IO.Path]::GetFullPath($sumsFull)
} else {
  $sumsFull = Join-Path $outDir 'SHA256SUMS'
}
$sumsDir = Split-Path -Parent $sumsFull
if ($sumsDir -and -not (Test-Path $sumsDir)) { New-Item -ItemType Directory -Force -Path $sumsDir | Out-Null }

# --- write latest.json (UTF-8 no BOM, LF) ------------------------------------
$json = $o | ConvertTo-Json -Depth 8
$json = ($json -replace "`r`n", "`n") -replace "`r", "`n"
if (-not $json.EndsWith("`n")) { $json = $json + "`n" }
[System.IO.File]::WriteAllText($outFull, $json, $utf8NoBom)

# Fail loudly if the file we just wrote is not parseable JSON.
try { $check = [System.IO.File]::ReadAllText($outFull, $utf8NoBom) | ConvertFrom-Json } catch {
  Fail ('latest.json written but does not parse: ' + $_.Exception.Message)
}
if ($check.version -ne $Version) { Fail 'latest.json self-check: version mismatch' }

# --- write SHA256SUMS (LF, no BOM) and verify it -----------------------------
$sb = New-Object System.Text.StringBuilder
foreach ($e in $sumEntries) {
  [void]$sb.Append(($e.Sha + '  ' + $e.Name + "`n"))
}
[System.IO.File]::WriteAllText($sumsFull, $sb.ToString(), $utf8NoBom)

# Read back and verify every single line against the file on disk.
$lines = @([System.IO.File]::ReadAllText($sumsFull, $utf8NoBom) -split "`n" | Where-Object { $_ -ne '' })
if ($lines.Count -ne $sumEntries.Count) {
  Fail ('SHA256SUMS line count ' + $lines.Count + ' != expected ' + $sumEntries.Count)
}
foreach ($e in $sumEntries) {
  $pat = '  ' + [regex]::Escape($e.Name) + '$'
  $line = $lines | Where-Object { $_ -match $pat } | Select-Object -First 1
  if (-not $line) { Fail ('SHA256SUMS missing entry: ' + $e.Name) }
  $listed = ($line -split ' ')[0].ToLower()
  $actual = Sha $e.Path
  if ($listed -ne $actual) {
    Fail ('SHA256SUMS mismatch for ' + $e.Name + ': listed=' + $listed + ' actual=' + $actual)
  }
  if ($listed -ne ([string]$e.Sha).ToLower()) {
    Fail ('SHA256SUMS entry drifted for ' + $e.Name)
  }
}

$binKeys = ($bins.Keys -join ',')
Write-Host ("wrote {0}: version={1} sha256={2} size={3} binaries=[{4}]" -f $outFull, $Version, $h, $s, $binKeys)
Write-Host ("wrote {0}: {1} entries, self-check OK" -f $sumsFull, $lines.Count)

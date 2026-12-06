<#
release.ps1 -- one-command release for the workbuddy2api public snapshot.
ASCII ONLY (PS 5.1 compatible; also runs on PS7).

Pipeline:
  1/6 build   : windows/amd64 (and linux/amd64 + linux/arm64 unless -SkipLinux),
                optional MSI; verify binary magic + machine type before publishing
  2/6 manifest: latest.json + SHA256SUMS, cross-checked against the files on disk
  3/6 push    : commit ONLY latest.json and push to origin main
  4/6 release : create the GitHub release
  5/6 upload  : core exe, linux binaries, MSI, RELEASE-NOTES.md, latest.json, SHA256SUMS
  6/6 cdn     : purge jsDelivr and verify it serves the new manifest

Usage (from the snapshot root or anywhere):
  pwsh -File scripts\update\release.ps1 -Version 1.11.8
  pwsh -File scripts\update\release.ps1 -Version 1.11.8 -SkipPush          # build+manifest only
  pwsh -File scripts\update\release.ps1 -Version 1.11.8 -SkipLinux         # windows only
  pwsh -File scripts\update\release.ps1 -Version 1.11.8 -BuildMsi -NotesFile .\notes.md

-SkipPush leaves the repo root untouched (latest.json is only copied there for the
real publish path); add -CopyManifestToRoot if a build-only run really needs it.

Requires: Go on PATH, git, and a GitHub token in Git Credential Manager
(the script reads it via: git credential fill; it never prints it).
#>
param(
  [Parameter(Mandatory=$true)][string]$Version,
  [switch]$SkipPush,
  [string]$Owner = 'susuqqim',
  [string]$Repo  = 'utils',
  # CDN side (jsDelivr gh/<cdnOwner>/<cdnRepo>@<cdnRef>): defaults to the same repo.
  [string]$CdnOwner = '',
  [string]$CdnRepo  = '',
  [string]$CdnRef   = 'main',
  [switch]$SkipCdn,
  # By default a stale CDN fails the release; this switch downgrades it to a warning.
  [switch]$AllowStaleCdn,
  # Linux artifacts. Built by default; -SkipLinux publishes a Windows-only release.
  [switch]$SkipLinux,
  # Build the MSI from scripts/native/build-msi.ps1 (or pass an existing one via -Msi).
  [switch]$BuildMsi,
  [string]$Msi = '',
  [string]$NotesFile = '',
  # Artifacts live in a dedicated directory: never write binaries into the repo root.
  [string]$ArtifactDir = '',
  # With -SkipPush the repo root is left untouched by default; this switch copies
  # latest.json there anyway (build-only runs that feed a local mirror / CDN test).
  [switch]$CopyManifestToRoot
)
$ErrorActionPreference = 'Stop'
$here = Split-Path -Parent $MyInvocation.MyCommand.Path
$snap = (Resolve-Path (Join-Path $here '..\..')).Path
Set-Location $snap
function Step([string]$m) { Write-Host ('==> ' + $m) -ForegroundColor Cyan }
function Info([string]$m) { Write-Host ('  ' + $m) }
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

# Read the first N bytes of a file (for magic-number checks).
function Get-Head([string]$path, [int]$n) {
  $fs = [System.IO.File]::OpenRead($path)
  try {
    $buf = New-Object byte[] $n
    $read = $fs.Read($buf, 0, $n)
    if ($read -lt $n) { throw ('file too short: ' + $path) }
    return $buf
  } finally { $fs.Dispose() }
}

function Assert-Mz([string]$path, [string]$label) {
  $h = Get-Head $path 2
  if ($h[0] -ne 0x4D -or $h[1] -ne 0x5A) {
    Fail ($label + ' is not a PE executable (no MZ magic): ' + $path)
  }
  Info ($label + ': MZ ok')
}

# ELF64, little-endian, e_machine must match the target arch or the binary will
# exec-fail on the user's machine (happens when GOARCH/GOOS leak between builds).
function Assert-Elf([string]$path, [int]$machineLo, [string]$label) {
  $h = Get-Head $path 20
  if ($h[0] -ne 0x7F -or $h[1] -ne 0x45 -or $h[2] -ne 0x4C -or $h[3] -ne 0x46) {
    Fail ($label + ' is not an ELF binary: ' + $path)
  }
  if ($h[4] -ne 2) { Fail ($label + ': EI_CLASS is not ELFCLASS64 (static build expected)') }
  if ($h[5] -ne 1) { Fail ($label + ': EI_DATA is not ELFDATA2LSB (little-endian)') }
  if ($h[18] -ne $machineLo -or $h[19] -ne 0x00) {
    Fail ($label + (': e_machine mismatch (got 0x{0:X2}{1:X2})' -f $h[19], $h[18]))
  }
  Info ($label + ': ELF64 LE machine ok')
}

Step '0/6 sanity: version + worktree'
if ($Version -notmatch '^\d+\.\d+\.\d+(-[A-Za-z0-9.]+)?$') { Fail 'Version must be x.y.z or x.y.z-<suffix>' }
$tag = 'v' + $Version
& git rev-parse --git-dir *> $null
if ($LASTEXITCODE -ne 0) { Fail ('not a git repo: ' + $snap) }
if (-not $SkipPush) {
  & git remote get-url origin *> $null
  if ($LASTEXITCODE -ne 0) { Fail 'no git remote named origin (needed to push latest.json)' }
}

if (-not $ArtifactDir) { $ArtifactDir = Join-Path $snap ('.release-dist\v' + $Version) }
elseif (-not [System.IO.Path]::IsPathRooted($ArtifactDir)) { $ArtifactDir = Join-Path $snap $ArtifactDir }
$ArtifactDir = [System.IO.Path]::GetFullPath($ArtifactDir)
if (-not (Test-Path $ArtifactDir)) { New-Item -ItemType Directory -Force -Path $ArtifactDir | Out-Null }
Info ('artifact dir: ' + $ArtifactDir)

# --- 1/6 build ---------------------------------------------------------------
Step '1/6 build'
$coreExe = Join-Path $ArtifactDir 'wb2api-core.exe'
$linAmd  = Join-Path $ArtifactDir 'wb2api-linux-amd64'
$linArm  = Join-Path $ArtifactDir 'wb2api-linux-arm64'

$env:CGO_ENABLED = '0'
$env:GOOS = 'windows'; $env:GOARCH = 'amd64'
Info 'windows/amd64 -> wb2api-core.exe'
& go build -trimpath -ldflags="-w" -o $coreExe .\cmd\server
if ($LASTEXITCODE -ne 0) { Fail 'go build (windows/amd64) failed' }

if (-not $SkipLinux) {
  $env:GOOS = 'linux'; $env:GOARCH = 'amd64'
  Info 'linux/amd64 -> wb2api-linux-amd64'
  & go build -trimpath -ldflags="-s -w" -o $linAmd .\cmd\server
  if ($LASTEXITCODE -ne 0) { Fail 'go build (linux/amd64) failed' }

  $env:GOOS = 'linux'; $env:GOARCH = 'arm64'
  Info 'linux/arm64 -> wb2api-linux-arm64'
  & go build -trimpath -ldflags="-s -w" -o $linArm .\cmd\server
  if ($LASTEXITCODE -ne 0) { Fail 'go build (linux/arm64) failed' }
}
Remove-Item Env:CGO_ENABLED -ErrorAction SilentlyContinue
Remove-Item Env:GOOS -ErrorAction SilentlyContinue
Remove-Item Env:GOARCH -ErrorAction SilentlyContinue

$sha  = Sha $coreExe
$size = (Get-Item $coreExe).Length
Info ('built wb2api-core.exe: sha256=' + $sha.Substring(0, 16) + '.. size=' + $size)

if ($BuildMsi -and -not $Msi) {
  Info 'building MSI via scripts/native/build-msi.ps1'
  & (Join-Path $here '..\native\build-msi.ps1') -Version $Version -CoreExe $coreExe -OutDir $ArtifactDir
  if ($LASTEXITCODE -ne 0) { Fail 'build-msi.ps1 failed' }
  $cand = Get-ChildItem -Path $ArtifactDir -Filter 'workbuddy2api-*-x64.msi' -ErrorAction SilentlyContinue |
          Sort-Object LastWriteTime -Descending | Select-Object -First 1
  if (-not $cand) { Fail 'MSI build reported success but no workbuddy2api-*-x64.msi was produced' }
  $Msi = $cand.FullName
}
if ($Msi) {
  $Msi = (Resolve-Path $Msi).Path
  Info ('msi: ' + $Msi)
}

# --- magic / arch gate (before anything is published) -----------------------
Step '1.5/6 verify binary magic + arch'
Assert-Mz $coreExe 'windows/amd64'
if (-not $SkipLinux) {
  Assert-Elf $linAmd 0x3E 'linux/amd64'
  Assert-Elf $linArm 0xB7 'linux/arm64'
}

# --- 2/6 manifest -----------------------------------------------------------
Step '2/6 manifest (latest.json + SHA256SUMS)'
$mkArgs = @{
  Version    = $Version
  Binary     = $coreExe
  RepoOwner  = $Owner
  RepoName   = $Repo
  OutFile    = (Join-Path $ArtifactDir 'latest.json')
  SumsFile   = (Join-Path $ArtifactDir 'SHA256SUMS')
  Msi        = $Msi
  NotesFile  = $NotesFile
}
if (-not $SkipLinux) { $mkArgs.LinuxAmd64 = $linAmd; $mkArgs.LinuxArm64 = $linArm }
& (Join-Path $here 'make-manifest.ps1') @mkArgs
if ($LASTEXITCODE -ne 0) { Fail 'make-manifest.ps1 failed' }

$manifestPath = Join-Path $ArtifactDir 'latest.json'
if (-not (Test-Path $manifestPath)) { Fail 'latest.json not produced' }
# Explicit UTF-8 decode: PS 5.1 Get-Content would read a BOM-less UTF-8 file as ANSI
# and mangle the Chinese release notes.
$mf = [System.IO.File]::ReadAllText($manifestPath, [System.Text.Encoding]::UTF8) | ConvertFrom-Json
if ($mf.version -ne $Version) { Fail ('manifest version mismatch: ' + $mf.version) }
if (([string]$mf.sha256).ToLower() -ne $sha) { Fail 'manifest sha256 mismatch (windows exe)' }
if ([int64]$mf.size -ne [int64]$size) { Fail 'manifest size mismatch (windows exe)' }

# Expected platform -> local file, validated one by one against the manifest.
$expectBins = [ordered]@{}
$expectBins['windows/amd64'] = $coreExe
if (-not $SkipLinux) {
  $expectBins['linux/amd64'] = $linAmd
  $expectBins['linux/arm64'] = $linArm
}
foreach ($k in $expectBins.Keys) {
  $prop = $mf.binaries.PSObject.Properties[$k]
  if (-not $prop) { Fail ('manifest binaries missing key: ' + $k) }
  $ent = $prop.Value
  $fsha = Sha $expectBins[$k]
  $fsize = (Get-Item $expectBins[$k]).Length
  if (([string]$ent.sha256).ToLower() -ne $fsha) { Fail ('manifest binaries[' + $k + '].sha256 mismatch') }
  if ([int64]$ent.size -ne [int64]$fsize) { Fail ('manifest binaries[' + $k + '].size mismatch') }
  if (-not $ent.url) { Fail ('manifest binaries[' + $k + '].url is empty') }
  Info ('binaries[' + $k + '] ok (' + $fsize + ' bytes)')
}
if ($Msi) {
  if (-not $mf.msi) { Fail 'manifest missing msi block' }
  $msha = Sha $Msi
  if (([string]$mf.msi.sha256).ToLower() -ne $msha) { Fail 'manifest msi.sha256 mismatch' }
  if ([int64]$mf.msi.size -ne [int64](Get-Item $Msi).Length) { Fail 'manifest msi.size mismatch' }
  Info 'msi block ok'
}

# SHA256SUMS: every line must match a file on disk, and every artifact must be listed.
$sumsPath = Join-Path $ArtifactDir 'SHA256SUMS'
if (-not (Test-Path $sumsPath)) { Fail 'SHA256SUMS not produced' }
$sumLines = @(Get-Content $sumsPath | Where-Object { $_ -ne '' })
$expectPairs = [ordered]@{}
$expectPairs['wb2api-core.exe'] = $coreExe
if (-not $SkipLinux) {
  $expectPairs['wb2api-linux-amd64'] = $linAmd
  $expectPairs['wb2api-linux-arm64'] = $linArm
}
if ($Msi) { $expectPairs[(Split-Path $Msi -Leaf)] = $Msi }
if ($sumLines.Count -ne $expectPairs.Count) {
  Fail ('SHA256SUMS has ' + $sumLines.Count + ' lines, expected ' + $expectPairs.Count)
}
foreach ($n in $expectPairs.Keys) {
  $line = $sumLines | Where-Object { $_ -match ('  ' + [regex]::Escape($n) + '$') } | Select-Object -First 1
  if (-not $line) { Fail ('SHA256SUMS missing: ' + $n) }
  $listed = ($line -split ' ')[0].ToLower()
  $actual = Sha $expectPairs[$n]
  if ($listed -ne $actual) { Fail ('SHA256SUMS mismatch: ' + $n) }
  Info ('sums ' + $n + ' ok')
}

if ($SkipPush) {
  # P2-5: -SkipPush must never touch the repo root working tree; copying the manifest
  # there is opt-in for build-only runs that need it (e.g. local CDN mirror tests).
  if ($CopyManifestToRoot) {
    Copy-Item $manifestPath (Join-Path $snap 'latest.json') -Force
    Info 'copied latest.json -> repo root (CopyManifestToRoot)'
  }
  Write-Host 'SkipPush: stopping after manifest'
  exit 0
}

Copy-Item $manifestPath (Join-Path $snap 'latest.json') -Force
Info 'copied latest.json -> repo root'

# --- 3/6 push ---------------------------------------------------------------
Step '3/6 commit + push latest.json'
# P2-6: disable interactive prompts before ANY git network operation (push below),
# not just before reading the credential -- a hung prompt blocks unattended releases.
$env:GIT_TERMINAL_PROMPT = '0'
$env:GCM_INTERACTIVE = 'never'
# Only latest.json: never "git add -A" (binaries and working keys must not ship).
# The commit is path-limited too, so unrelated staged files in a dirty worktree are
# left alone instead of being swept into the release commit.
& git add latest.json
if ($LASTEXITCODE -ne 0) { Fail 'git add latest.json failed' }
& git diff --cached --quiet -- latest.json
$hasStaged = ($LASTEXITCODE -ne 0)
if ($hasStaged) {
  & git -c user.name="workbuddy2api" -c user.email="noreply@local" commit -m ('release: ' + $tag) -- latest.json
  if ($LASTEXITCODE -ne 0) { Fail 'git commit failed' }
  & git push origin main
  if ($LASTEXITCODE -ne 0) { Fail 'git push failed' }
  Info 'pushed latest.json to origin main'
} else {
  Info 'latest.json unchanged; nothing to push'
}

# --- 4/6 release ------------------------------------------------------------
Step ('4/6 create GitHub release ' + $tag)
# GIT_TERMINAL_PROMPT / GCM_INTERACTIVE were already forced non-interactive in 3/6.
$cred = "protocol=https`nhost=github.com`n`n" | & git credential fill 2>$null
$tok = ($cred | Where-Object { $_ -like 'password=*' } | Select-Object -First 1) -replace '^password=',''
if (-not $tok) { Fail 'no GitHub credential in Git Credential Manager' }
$hdr = @{ Authorization = "Bearer $tok"; Accept = "application/vnd.github+json" }

$relBody = ('workbuddy2api ' + $Version)
if ($NotesFile -and (Test-Path $NotesFile)) {
  $relBody = [System.IO.File]::ReadAllText((Resolve-Path $NotesFile).Path, [System.Text.Encoding]::UTF8)
}
$body = @{ tag_name = $tag; name = $tag; body = $relBody; draft = $false; prerelease = $false } | ConvertTo-Json
$rel = $null
try {
  $rel = Invoke-RestMethod -Method Post -Uri ("https://api.github.com/repos/$Owner/$Repo/releases") -Headers $hdr -Body $body -ContentType 'application/json' -TimeoutSec 90
} catch {
  # Re-running a release must be possible: reuse the existing tag instead of dying.
  try {
    $rel = Invoke-RestMethod -Uri ("https://api.github.com/repos/$Owner/$Repo/releases/tags/$tag") -Headers $hdr -TimeoutSec 60
    Info ('release already exists (id=' + $rel.id + '); reusing it')
  } catch {
    Fail ('create release failed: ' + $_.Exception.Message)
  }
}
Write-Host ('  release id=' + $rel.id + ' url=' + $rel.html_url)

# --- 5/6 upload -------------------------------------------------------------
Step '5/6 upload assets'
$assets = @(
  @{ p = $coreExe;                  n = 'wb2api-core.exe' }
)
if (-not $SkipLinux) {
  $assets += @{ p = $linAmd; n = 'wb2api-linux-amd64' }
  $assets += @{ p = $linArm; n = 'wb2api-linux-arm64' }
}
if ($Msi) { $assets += @{ p = $Msi; n = (Split-Path $Msi -Leaf) } }
if ($NotesFile -and (Test-Path $NotesFile)) {
  $assets += @{ p = (Resolve-Path $NotesFile).Path; n = 'RELEASE-NOTES.md' }
}
$assets += @{ p = $manifestPath; n = 'latest.json' }
$assets += @{ p = $sumsPath;     n = 'SHA256SUMS' }

# Existing assets with the same name block re-upload; delete them first.
try {
  $existing = Invoke-RestMethod -Uri ("https://api.github.com/repos/$Owner/$Repo/releases/$($rel.id)/assets?per_page=100") -Headers $hdr -TimeoutSec 60
} catch { $existing = @() }
$dropNames = New-Object System.Collections.ArrayList
foreach ($a in $assets) { [void]$dropNames.Add($a.n) }
if ($SkipLinux) {
  # P2-10: a Windows-only release must not leave the previous run's Linux assets
  # behind -- the remote asset set has to match latest.json exactly.
  [void]$dropNames.Add('wb2api-linux-amd64')
  [void]$dropNames.Add('wb2api-linux-arm64')
}
foreach ($n in $dropNames) {
  $dup = @($existing) | Where-Object { $_ -and $_.name -eq $n } | Select-Object -First 1
  if ($dup) {
    try {
      Invoke-RestMethod -Method Delete -Uri ("https://api.github.com/repos/$Owner/$Repo/releases/assets/" + $dup.id) -Headers $hdr -TimeoutSec 60 | Out-Null
      Info ('removed stale asset ' + $n)
    } catch { Info ('could not remove stale asset ' + $n + ' (continuing)') }
  }
}
foreach ($a in $assets) {
  if (-not (Test-Path $a.p)) { Info ('skip missing ' + $a.n); continue }
  $url = "https://uploads.github.com/repos/$Owner/$Repo/releases/$($rel.id)/assets?name=$($a.n)"
  try {
    $r = Invoke-WebRequest -UseBasicParsing -Method Post -Uri $url -Headers $hdr -InFile $a.p -ContentType 'application/octet-stream' -TimeoutSec 600
    Info ('uploaded ' + $a.n + ' HTTP ' + $r.StatusCode)
  } catch { Fail ('upload failed: ' + $a.n + ' ' + $_.Exception.Message) }
}

# --- 6/6 cdn ----------------------------------------------------------------
Step '6/6 purge CDN manifest cache + verify'
if ($SkipCdn) {
  Write-Host 'SkipCdn: CDN cache not purged; users may keep seeing the previous version for a while'
} else {
  if (-not $CdnOwner) { $CdnOwner = $Owner }
  if (-not $CdnRepo)  { $CdnRepo  = $Repo }
  & (Join-Path $here 'purge-cdn.ps1') -Manifest '.\latest.json' -Owner $CdnOwner -Repo $CdnRepo -Ref $CdnRef
  $cdnExit = $LASTEXITCODE
  if ($cdnExit -eq 1) {
    if ($AllowStaleCdn) {
      Write-Host 'WARN: CDN still serves the old manifest (AllowStaleCdn: continuing)' -ForegroundColor Yellow
    } else {
      Fail 'CDN still serves the old manifest; users keep seeing the previous version (use -AllowStaleCdn to relax)'
    }
  } elseif ($cdnExit -eq 2) {
    Write-Host 'WARN: CDN unreachable from this host; freshness not verified (release itself succeeded)' -ForegroundColor Yellow
  }
}
Write-Host ('DONE: ' + $rel.html_url + '  (users get the update via wb2api-update.ps1 / wb2api-update.sh once latest.json is on main)') -ForegroundColor Green

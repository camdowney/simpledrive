# Decrypts this vault into a new folder on your Desktop. Right-click > Run with PowerShell.
param([string]$Out)

$ErrorActionPreference = "Stop"
$vault = $PSScriptRoot
$work = $null
$exitCode = 0

function Finish($code) {
  Write-Host ""
  Read-Host "Press Enter to close" | Out-Null
  exit $code
}

if (-not (Get-Command age -ErrorAction SilentlyContinue)) {
  Write-Host "This script needs the age command. Install it, then run this again:"
  Write-Host "  winget install FiloSottile.age"
  Write-Host "Open a new PowerShell window after installing, so it can find age."
  Finish 1
}

if ($Out) {
  if (Test-Path -LiteralPath $Out) {
    Write-Host "`"$Out`" already exists. Name a folder that doesn't exist yet."
    Finish 1
  }
} else {
  $base = Join-Path ([Environment]::GetFolderPath("Desktop")) ((Split-Path $vault -Leaf) + " (decrypted)")
  $Out = $base
  $n = 2
  while (Test-Path -LiteralPath $Out) {
    $Out = "$base $n"
    $n++
  }
}

# Windows refuses these in a filename, but another system may have allowed them in the vault.
function Clean-Part([string]$part) {
  return ($part -replace '[<>:"\\|?*]', '_').TrimEnd(' ', '.')
}

# Null for a path that would leave the output folder.
function Resolve-Dir($dir) {
  if (-not $dir) { $dir = "/" }
  $parts = @($dir -split "/" | Where-Object { $_ })
  if ($parts | Where-Object { $_ -eq "." -or $_ -eq ".." }) { return $null }
  $path = $Out
  foreach ($p in $parts) { $path = Join-Path $path (Clean-Part $p) }
  return $path
}

try {
  $work = Join-Path ([IO.Path]::GetTempPath()) ("vault-" + [guid]::NewGuid())
  [void][IO.Directory]::CreateDirectory($work)
  $key = Join-Path $work "key"

  Write-Host "Enter the vault password. If that fails, you'll be asked for the recovery code."
  & age -d -o $key (Join-Path $vault "vault.key.age")
  if ($LASTEXITCODE -ne 0) {
    Remove-Item -LiteralPath $key -ErrorAction SilentlyContinue
    Write-Host ""
    Write-Host "That didn't open it. Enter the recovery code instead."
    & age -d -o $key (Join-Path $vault "vault.recovery.age")
    if ($LASTEXITCODE -ne 0) { throw "Neither the password nor the recovery code opened this vault." }
  }

  # Read from a file, not age's output: PowerShell would decode that in the console's code page.
  $indexFile = Join-Path $work "index.json"
  $indexAge = Join-Path $vault "index.age"
  if (Test-Path -LiteralPath $indexAge) {
    & age -d -i $key -o $indexFile $indexAge
    if ($LASTEXITCODE -ne 0) { throw "Could not decrypt index.age." }
    $index = Get-Content -LiteralPath $indexFile -Raw -Encoding UTF8 | ConvertFrom-Json
  } else {
    Write-Host "index.age is missing, so filenames are lost. See 'If the index is lost' in RECOVERY.md."
    $index = [pscustomobject]@{ files = $null; dirs = $null }
  }

  [void][IO.Directory]::CreateDirectory($Out)
  if ($index.dirs) {
    foreach ($d in $index.dirs.PSObject.Properties) {
      $target = Resolve-Dir $d.Name
      if ($target) { [void][IO.Directory]::CreateDirectory($target) }
    }
  }

  $done = 0
  $failed = 0
  if ($index.files) {
    foreach ($f in $index.files.PSObject.Properties) {
      $blob = $f.Name
      $name = [string]$f.Value.name
      $target = Resolve-Dir $f.Value.dir
      if (-not $target -or $name -in @("", ".", "..") -or $name.Contains("/") -or $blob -notmatch '^[0-9A-Za-z]+$') {
        Write-Host "Skipped an entry with an unsafe name: $name"
        $failed++
        continue
      }
      $shown = ([string]$f.Value.dir).Trim("/")
      Write-Host ("  " + $(if ($shown) { "$shown/" } else { "" }) + $name)
      $source = Join-Path $vault $blob
      if (-not (Test-Path -LiteralPath $source)) {
        Write-Host "    missing from the vault folder ($blob)"
        $failed++
        continue
      }
      [void][IO.Directory]::CreateDirectory($target)
      & age -d -i $key -o (Join-Path $target (Clean-Part $name)) $source
      if ($LASTEXITCODE -eq 0) { $done++ } else { $failed++ }
    }
  }

  Write-Host ""
  Write-Host "Decrypted $done file(s) into:"
  Write-Host "  $Out"
  if ($failed -gt 0) { Write-Host "$failed file(s) could not be decrypted; see the messages above." }
  Invoke-Item -LiteralPath $Out
} catch {
  Write-Host ""
  Write-Host $_.Exception.Message -ForegroundColor Red
  $exitCode = 1
} finally {
  if ($work) { Remove-Item -LiteralPath $work -Recurse -Force -ErrorAction SilentlyContinue }
}
Finish $exitCode

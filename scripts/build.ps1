param(
  [switch]$Slim,
  [switch]$Install,
  [string]$OutDir = "dist"
)

$ErrorActionPreference = "Stop"

$repoRoot = Split-Path -Parent $PSScriptRoot
Push-Location $repoRoot
try {
  $env:CGO_ENABLED = "0"

  $argsList = @("build", "-trimpath")
  if ($Slim) {
    $omitTags = (Get-Content -LiteralPath (Join-Path $PSScriptRoot "slim-tags.txt")) -join ","
    $argsList += @("-tags", $omitTags, "-ldflags=-s -w")
  }

  $targetPath = if ($Install) {
    $binDir = Join-Path $HOME ".local\bin"
    New-Item -ItemType Directory -Force -Path $binDir | Out-Null
    Join-Path $binDir "taildock.exe"
  } else {
    $absOut = Join-Path $repoRoot $OutDir
    New-Item -ItemType Directory -Force -Path $absOut | Out-Null
    Join-Path $absOut "taildock.exe"
  }

  $argsList += @("-o", $targetPath, "./cmd/taildock")

  $mode = if ($Slim) { "slim" } else { "dev" }
  Write-Host "Building taildock ($mode) -> $targetPath"
  & go @argsList
  if ($LASTEXITCODE -ne 0) {
    exit $LASTEXITCODE
  }

  $sizeMB = [math]::Round((Get-Item $targetPath).Length / 1MB, 2)
  Write-Host "Built $targetPath ($sizeMB MB)"
} finally {
  Pop-Location
}

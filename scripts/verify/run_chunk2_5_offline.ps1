<#
.SYNOPSIS
  Repeatable Windows PowerShell offline verification harness for Chunks 2–5.
  Unsets all database URL env vars so no remote database is ever contacted.

.PARAMETER PgReactDir
  Path to sibling pg-react repository (defaults to ..\pg-react).

.PARAMETER RunWslChecks
  When specified, also runs test_backup_db_pgpass.sh and targeted Go -race tests inside WSL Ubuntu.
#>
[CmdletBinding()]
param(
  [string]$PgReactDir = "",
  [switch]$RunWslChecks
)

$ErrorActionPreference = "Continue"
$RepoRoot = Resolve-Path (Join-Path $PSScriptRoot "..\..")
if ([string]::IsNullOrWhiteSpace($PgReactDir)) {
  $PgReactDir = Join-Path $RepoRoot "..\pg-react"
}

$envVarsToClear = @(
  "TEST_DATABASE_URL",
  "DATABASE_URL",
  "DATABASE_URL_UNPOOLED",
  "TEST_PG_PERF_DATABASE_URL",
  "STAGING_DATABASE_URL",
  "STAGING_DATABASE_URL_UNPOOLED",
  "PROD_DATABASE_URL",
  "REQUIRE_DB",
  "ALLOW_REMOTE_TEST_DB"
)
foreach ($name in $envVarsToClear) {
  Remove-Item "Env:$name" -ErrorAction SilentlyContinue
}

$failures = @()
function Invoke-VerifyStep {
  param([string]$Name, [scriptblock]$Action)
  Write-Host "`n=== [STEP] $Name ===" -ForegroundColor Cyan
  & $Action
  if ($LASTEXITCODE -ne 0) {
    Write-Host "=== [FAIL] $Name (exit $LASTEXITCODE) ===" -ForegroundColor Red
    $script:failures += "$Name (exit $LASTEXITCODE)"
  } else {
    Write-Host "=== [PASS] $Name ===" -ForegroundColor Green
  }
}

Push-Location $RepoRoot
try {
  Invoke-VerifyStep "go vet ./..." { go vet ./... }
  Invoke-VerifyStep "Gate 07 lock-safety linter" { go test -count=1 -v -run TestGate07_LockSafetyStaticLinter ./internal/postgres }
  Invoke-VerifyStep "Chunk 2-5 offline Go tests" {
    go test -count=1 `
      ./internal/config `
      ./internal/auth `
      ./internal/kyc `
      ./internal/finance `
      ./internal/api `
      ./internal/postgres `
      ./cmd/mfa-bootstrap `
      ./cmd/join-pending-expiry `
      ./cmd/cashfree-poll `
      ./cmd/kyc-expiry
  }
} finally {
  Pop-Location
}

if (Test-Path $PgReactDir) {
  Push-Location $PgReactDir
  try {
    Invoke-VerifyStep "pg-react lint" { npm run lint }
    Invoke-VerifyStep "pg-react check:error-codes" {
      $env:PG_GO_ERROR_CODES = Join-Path $RepoRoot "internal\apierr\error-codes.json"
      npm run check:error-codes
    }
    Invoke-VerifyStep "pg-react test" { npm test }
  } finally {
    Pop-Location
  }
} else {
  Write-Host "=== [SKIP] pg-react not found at $PgReactDir ===" -ForegroundColor Yellow
}

if ($RunWslChecks -and (Get-Command wsl -ErrorAction SilentlyContinue)) {
  Invoke-VerifyStep "WSL Ubuntu test_backup_db_pgpass.sh" {
    wsl -d Ubuntu -e sh -c 'cd /mnt/c/Users/divak/Downloads/pg-go && bash deploy/systemd/tests/test_backup_db_pgpass.sh'
  }
  Invoke-VerifyStep "WSL Ubuntu Go -race (core Chunk 2-5)" {
    wsl -d Ubuntu -e sh -c 'cd /mnt/c/Users/divak/Downloads/pg-go && unset TEST_DATABASE_URL DATABASE_URL REQUIRE_DB ALLOW_REMOTE_TEST_DB && go test -race -count=1 ./internal/config ./internal/auth ./internal/kyc ./internal/finance ./cmd/mfa-bootstrap ./cmd/join-pending-expiry'
  }
}

Write-Host "`n=== SUMMARY ===" -ForegroundColor Cyan
if ($failures.Count -eq 0) {
  Write-Host "All executed steps PASSED." -ForegroundColor Green
  exit 0
} else {
  Write-Host "Failed steps ($($failures.Count)):" -ForegroundColor Red
  foreach ($f in $failures) { Write-Host "  - $f" -ForegroundColor Red }
  exit 1
}

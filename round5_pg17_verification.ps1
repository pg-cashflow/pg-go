# Round 5 PostgreSQL 17 verification.
# Run from the pg-go repository root in PowerShell 5.1+.
# This script requires explicit local TEST_DATABASE_URL and TEST_MAINT_DATABASE_URL values.
# It never reads .env for test database selection and refuses remote database hosts.

$ErrorActionPreference = 'Stop'

function Get-DbUri([string]$Value, [string]$Name) {
    if ([string]::IsNullOrWhiteSpace($Value)) {
        throw "$Name is required. Set it in this PowerShell session; do not paste credentials into chat."
    }
    try { return [System.Uri]$Value } catch { throw "$Name is not a valid PostgreSQL URI." }
}

function Assert-LoopbackUri([System.Uri]$Uri, [string]$Name) {
    $hostName = $Uri.Host.TrimStart('[').TrimEnd(']')
    if ($hostName -notin @('127.0.0.1', 'localhost', '::1')) {
        throw "$Name must use a loopback host. Refusing remote database host '$hostName'."
    }
}

function Find-Psql {
    $cmd = Get-Command psql -ErrorAction SilentlyContinue
    if ($cmd) { return $cmd.Source }
    $fallback = 'C:\Program Files\PostgreSQL\17\bin\psql.exe'
    if (Test-Path -LiteralPath $fallback) { return $fallback }
    throw 'psql not found on PATH or at C:\Program Files\PostgreSQL\17\bin\psql.exe'
}

if (-not (Test-Path -LiteralPath '.\go.mod')) {
    throw 'Run this script from the pg-go repository root.'
}

$testUri = Get-DbUri $env:TEST_DATABASE_URL 'TEST_DATABASE_URL'
$maintUri = Get-DbUri $env:TEST_MAINT_DATABASE_URL 'TEST_MAINT_DATABASE_URL'
Assert-LoopbackUri $testUri 'TEST_DATABASE_URL'
Assert-LoopbackUri $maintUri 'TEST_MAINT_DATABASE_URL'

$testDbName = [System.Uri]::UnescapeDataString($testUri.AbsolutePath.TrimStart('/'))
$maintDbName = [System.Uri]::UnescapeDataString($maintUri.AbsolutePath.TrimStart('/'))
if ($testDbName -ne 'pg_go_test' -or $maintDbName -ne 'pg_go_test') {
    throw "Both test URLs must target the disposable pg_go_test database. Got TEST='$testDbName', MAINT='$maintDbName'."
}

$psql = Find-Psql

# Clear application and remote variables. The test harness reads only TEST_DATABASE_URL.
$env:DATABASE_URL = ''
$env:DATABASE_URL_UNPOOLED = ''
$env:DATABASE_MAINT_URL = ''
$env:ALLOW_REMOTE_TEST_DB = ''
$env:REQUIRE_DB = '1'
$env:TEST_DATABASE_ALLOWLIST = 'pg_go_test'
$env:TEST_DATABASE_MAINT_URL = $env:TEST_MAINT_DATABASE_URL

$results = New-Object System.Collections.Generic.List[object]

function Invoke-Step([string]$Name, [scriptblock]$Action) {
    Write-Host "`n=== $Name ===" -ForegroundColor Cyan
    $global:LASTEXITCODE = 0
    $code = 0
    try {
        & $Action
        if ($null -ne $LASTEXITCODE -and $LASTEXITCODE -ne 0) {
            $code = $LASTEXITCODE
        }
    } catch {
        Write-Host "ERROR: $($_.Exception.Message)" -ForegroundColor Red
        $code = 1
    }
    $status = if ($code -eq 0) { 'PASS' } else { 'FAIL' }
    $color = if ($code -eq 0) { 'Green' } else { 'Red' }
    Write-Host "[$status] $Name (exit=$code)" -ForegroundColor $color
    $results.Add([PSCustomObject]@{ Step = $Name; Status = $status; ExitCode = $code })
}

Invoke-Step '1. PostgreSQL identity and version check (admin, >= PG17)' {
    & $psql $env:TEST_DATABASE_URL -v ON_ERROR_STOP=1 -c "SELECT current_database(), current_user, session_user, current_setting('server_version_num')::int AS server_version_num; DO `$`$ BEGIN IF current_setting('server_version_num')::int < 170000 THEN RAISE EXCEPTION 'PostgreSQL >= 17 required, got %', current_setting('server_version_num'); END IF; IF current_database() <> 'pg_go_test' THEN RAISE EXCEPTION 'Expected database pg_go_test, got %', current_database(); END IF; END `$`$;"
}

if ($results[0].ExitCode -ne 0) {
    Write-Host 'Aborting before migrations: PostgreSQL identity/version gate failed.' -ForegroundColor Red
    $results | Format-Table -AutoSize
    exit 1
}

Invoke-Step '2. Apply migrations to pg_go_test' {
    go run ./cmd/migrate -url $env:TEST_DATABASE_URL
}

Invoke-Step '3. Maintenance role privilege checks (TEST_MAINT_DATABASE_URL)' {
    & $psql $env:TEST_MAINT_DATABASE_URL -v ON_ERROR_STOP=1 -f '.\round5_maint_privilege_checks.sql'
}

Invoke-Step '4. Auth audit idempotency and append-only test' {
    go test -v -count=1 -run '^TestAuthAuditEventsAppInsertOnlyAndAppendOnly$' ./internal/postgres
}

Invoke-Step '5. C3-08 advisory lock tests (3 consecutive runs)' {
    go test -v -count=3 -run '^(TestC308_AdvisoryLock_SerializesAndReleasesOnRollback|TestC308_TwoConcurrentApproveManualReviewTx_SymmetricDuplicateAndAudit)$' ./internal/postgres
}

Invoke-Step '6. Full DB-backed packages (postgres, api, auth, kyc, payment, finance, billing, jobs, cashfree)' {
    go test -count=1 -timeout 15m `
        ./internal/postgres `
        ./internal/api `
        ./internal/auth `
        ./internal/kyc `
        ./internal/payment `
        ./internal/finance `
        ./internal/billing `
        ./internal/jobs `
        ./internal/cashfree
}

Write-Host "`n=== Round 5 Summary ===" -ForegroundColor Cyan
$results | Format-Table -AutoSize

$failed = @($results | Where-Object { $_.ExitCode -ne 0 })
if ($failed.Count -gt 0) {
    exit 1
}
exit 0

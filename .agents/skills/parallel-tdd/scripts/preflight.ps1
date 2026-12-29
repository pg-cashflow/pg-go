[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)]
    [ValidateSet('Worker', 'Integration')]
    [string]$Role,

    [ValidateSet('Unit', 'Integration')]
    [string]$TestKind = 'Unit',

    [Parameter(Mandatory = $true)]
    [ValidatePattern('^[a-z0-9]+(?:-[a-z0-9]+)*$')]
    [string]$FeatureSlug,

    [ValidatePattern('^[a-z0-9]+(?:-[a-z0-9]+)*$')]
    [string]$AgentId,

    [ValidatePattern('^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$')]
    [string]$IssueId,

    [ValidateRange(1, 3)]
    [int]$Max = 2,

    [switch]$IsolatedDb,

    [string]$RepositoryRoot
)

Set-StrictMode -Version 2.0
$ErrorActionPreference = 'Stop'

function Resolve-GitLayout {
    param([string]$RequestedRoot)

    if ([string]::IsNullOrWhiteSpace($RequestedRoot)) {
        $candidate = [System.IO.Path]::GetFullPath((Join-Path $PSScriptRoot '..\..\..\..'))
    }
    else {
        $candidate = [System.IO.Path]::GetFullPath($RequestedRoot)
    }

    $topOutput = & git -C $candidate rev-parse --show-toplevel 2>$null
    if ($LASTEXITCODE -ne 0 -or [string]::IsNullOrWhiteSpace(($topOutput | Out-String).Trim())) {
        throw "Cannot resolve a Git worktree at '$candidate'."
    }
    $worktreeRoot = [System.IO.Path]::GetFullPath([string]($topOutput | Select-Object -First 1))

    $commonOutput = & git -C $worktreeRoot rev-parse --git-common-dir 2>$null
    if ($LASTEXITCODE -ne 0 -or [string]::IsNullOrWhiteSpace(($commonOutput | Out-String).Trim())) {
        throw 'Cannot resolve the Git common directory; refusing to run with worktree-local ownership state.'
    }
    $commonPath = [string]($commonOutput | Select-Object -First 1)
    if (-not [System.IO.Path]::IsPathRooted($commonPath)) {
        $commonPath = Join-Path $worktreeRoot $commonPath
    }
    $commonPath = [System.IO.Path]::GetFullPath($commonPath)
    $commonDirectory = New-Object -TypeName System.IO.DirectoryInfo -ArgumentList $commonPath
    if ($null -eq $commonDirectory.Parent) {
        throw "Cannot derive primary worktree root from '$commonPath'."
    }

    return [pscustomobject]@{
        MainRoot = $commonDirectory.Parent.FullName
        WorktreeRoot = $worktreeRoot
    }
}

function Get-DatabaseIdentity {
    param([string]$RawUrl)

    if ([string]::IsNullOrWhiteSpace($RawUrl)) {
        throw 'Integration tests require an explicit TEST_DATABASE_URL.'
    }
    $uri = $null
    if (-not [System.Uri]::TryCreate($RawUrl, [System.UriKind]::Absolute, [ref]$uri)) {
        throw 'Parallel integration requires a postgres:// or postgresql:// URL. Use serialized integration for other DSN formats.'
    }
    if ($uri.Scheme -notin @('postgres', 'postgresql')) {
        throw 'Parallel integration requires a postgres:// or postgresql:// URL.'
    }
    $query = $uri.Query.TrimStart('?')
    if ($query -match '(?i)(^|&)(host|hostaddr|port|dbname|service|servicefile)=') {
        throw 'Host/port/dbname/service URL overrides are not supported for parallel DB identity checks. Use serialized integration.'
    }

    $databaseName = [System.Uri]::UnescapeDataString($uri.AbsolutePath.Trim('/'))
    if ([string]::IsNullOrWhiteSpace($databaseName)) {
        throw 'TEST_DATABASE_URL has no database name in its URL path.'
    }
    $hostName = $uri.DnsSafeHost.TrimStart([char]'[').TrimEnd([char]']').ToLowerInvariant()
    if ([string]::IsNullOrWhiteSpace($hostName)) {
        throw 'TEST_DATABASE_URL has no single host.'
    }
    $port = $uri.Port
    if ($port -le 0) { $port = 5432 }

    $allowedNames = @('pg_test', 'pg_cashflow_test')
    if (-not [string]::IsNullOrWhiteSpace($env:TEST_DATABASE_ALLOWLIST)) {
        $extraAllowedNames = @($env:TEST_DATABASE_ALLOWLIST.Split(',') | ForEach-Object { $_.Trim().ToLowerInvariant() } | Where-Object { $_ -ne '' })
        $allowedNames += $extraAllowedNames
    }
    if ($allowedNames -notcontains $databaseName.ToLowerInvariant()) {
        throw "Database '$databaseName' is not in internal/testutil's default allowlist or TEST_DATABASE_ALLOWLIST."
    }

    $loopback = $false
    if ($hostName -eq 'localhost') {
        $loopback = $true
    }
    else {
        $parsedIp = $null
        if ([System.Net.IPAddress]::TryParse($hostName, [ref]$parsedIp)) {
            $loopback = [System.Net.IPAddress]::IsLoopback($parsedIp)
        }
    }
    if (-not $loopback -and $env:ALLOW_REMOTE_TEST_DB -ne '1') {
        throw 'Remote TEST_DATABASE_URL is rejected by default. Use a local loopback PostgreSQL test database.'
    }
    if (-not $loopback -and $env:ALLOW_REMOTE_TEST_DB -eq '1') {
        foreach ($protectedName in @('PROD_DATABASE_URL', 'STAGING_DATABASE_URL', 'STAGING_DATABASE_URL_UNPOOLED')) {
            $protectedValue = [Environment]::GetEnvironmentVariable($protectedName)
            if (-not [string]::IsNullOrWhiteSpace($protectedValue) -and $protectedValue -eq $RawUrl) {
                throw "TEST_DATABASE_URL matches protected variable $protectedName."
            }
        }
    }

    $hostIdentity = if ($loopback) { 'loopback' } else { $hostName }
    $identity = '{0}|{1}|{2}|{3}' -f $uri.Scheme.ToLowerInvariant(), $hostIdentity, $port, $databaseName.ToLowerInvariant()
    $sha = [System.Security.Cryptography.SHA256]::Create()
    try {
        $identityBytes = [System.Text.Encoding]::UTF8.GetBytes($identity)
        $hash = $sha.ComputeHash($identityBytes)
        $fingerprint = ([System.BitConverter]::ToString($hash)).Replace('-', '').ToLowerInvariant()
    }
    finally {
        $sha.Dispose()
    }

    return [pscustomobject]@{
        DatabaseName = $databaseName
        Host = $hostName
        Port = $port
        Fingerprint = $fingerprint
    }
}

function Get-ClaimFiles {
    param([string]$Root)
    if (-not (Test-Path -LiteralPath $Root -PathType Container)) {
        return @()
    }
    return @(Get-ChildItem -LiteralPath $Root -Filter '*.lock.json' -File)
}

function Read-Claim {
    param([System.IO.FileInfo]$File)
    try {
        return (Get-Content -LiteralPath $File.FullName -Raw | ConvertFrom-Json)
    }
    catch {
        throw "Claim '$($File.FullName)' is unreadable. Fail closed; do not delete it automatically."
    }
}

try {
    $testDatabaseUrl = $env:TEST_DATABASE_URL

    if ($Role -eq 'Worker') {
        if ([string]::IsNullOrWhiteSpace($AgentId) -or [string]::IsNullOrWhiteSpace($IssueId)) {
            throw 'Worker preflight requires -AgentId and -IssueId.'
        }
    }
    if ($Role -eq 'Integration' -and -not [string]::IsNullOrWhiteSpace($AgentId)) {
        throw 'Integration role does not accept -AgentId; it is the single integration owner.'
    }
    if ($Role -eq 'Integration' -and -not [string]::IsNullOrWhiteSpace($IssueId)) {
        throw 'Integration role does not claim an individual issue. Omit -IssueId.'
    }

    $layout = Resolve-GitLayout -RequestedRoot $RepositoryRoot
    $mainRoot = $layout.MainRoot
    $worktreeRoot = $layout.WorktreeRoot
    $branchOutput = & git -C $worktreeRoot branch --show-current 2>$null
    if ($LASTEXITCODE -ne 0) { throw 'Cannot read the current Git branch.' }
    $branch = ([string]($branchOutput | Select-Object -First 1)).Trim()
    if ([string]::IsNullOrWhiteSpace($branch)) { throw 'Detached HEAD is not allowed for Parallel TDD.' }

    if ($Role -eq 'Worker') {
        $expectedBranch = 'agent/{0}/{1}' -f $FeatureSlug, $AgentId
        $expectedPath = [System.IO.Path]::GetFullPath((Join-Path $mainRoot ('.worktrees\{0}\{1}' -f $FeatureSlug, $AgentId)))
    }
    else {
        $expectedBranch = 'feature/{0}' -f $FeatureSlug
        $expectedPath = [System.IO.Path]::GetFullPath((Join-Path $mainRoot ('.worktrees\{0}\integration' -f $FeatureSlug)))
    }

    if ($branch -cne $expectedBranch) {
        throw "Branch mismatch. Expected '$expectedBranch', found '$branch'."
    }
    if (-not $worktreeRoot.Equals($expectedPath, [System.StringComparison]::OrdinalIgnoreCase)) {
        throw "Worktree mismatch. Expected '$expectedPath', found '$worktreeRoot'."
    }

    $gitWorktrees = & git -C $worktreeRoot worktree list --porcelain 2>$null
    if ($LASTEXITCODE -ne 0) {
        throw 'Cannot inspect the registered Git worktree list.'
    }
    $registeredWorktree = $false
    foreach ($worktreeLine in $gitWorktrees) {
        if ($worktreeLine.StartsWith('worktree ')) {
            $listedPath = [System.IO.Path]::GetFullPath($worktreeLine.Substring(9))
            if ($listedPath.Equals($worktreeRoot, [System.StringComparison]::OrdinalIgnoreCase)) {
                $registeredWorktree = $true
                break
            }
        }
    }
    if (-not $registeredWorktree) {
        throw 'Current directory is not listed as a registered Git worktree.'
    }

    $LockRoot = Join-Path $mainRoot '.sixth-sense\work\claims'
    $claimFiles = @(Get-ClaimFiles -Root $LockRoot)
    $claims = @()
    foreach ($claimFile in $claimFiles) {
        $claims += Read-Claim -File $claimFile
    }

    if ($Role -eq 'Worker') {
        $currentClaim = $null
        for ($index = 0; $index -lt $claimFiles.Count; $index++) {
            if ($claimFiles[$index].Name -ceq ($IssueId + '.lock.json')) {
                $currentClaim = $claims[$index]
                break
            }
        }
        if ($null -eq $currentClaim) {
            throw "No atomic claim found for issue '$IssueId'. Acquire the issue lock before preflight."
        }
        if ($currentClaim.agent_id -cne $AgentId) {
            throw "Issue '$IssueId' is claimed by '$($currentClaim.agent_id)', not '$AgentId'."
        }

        $otherClaims = @($claims | Where-Object { $_.issue_id -cne $IssueId })
        if ($otherClaims.Count -ge $Max) {
            throw "Concurrency limit reached: $($otherClaims.Count + 1) claimed workers including this issue, max=$Max."
        }

        if ($TestKind -eq 'Unit') {
            if ($env:REQUIRE_DB -eq '1' -or -not [string]::IsNullOrWhiteSpace($env:TEST_DATABASE_URL) -or -not [string]::IsNullOrWhiteSpace($testDatabaseUrl)) {
                throw 'Unit-only worker preflight requires REQUIRE_DB unset and TEST_DATABASE_URL empty. Use serialized integration or an Integration-scoped isolated DB claim.'
            }
            if ($currentClaim.test_scope -ne 'Unit') {
                throw 'Unit test preflight requires the current issue claim to have test_scope=Unit.'
            }
        }
        else {
            if (-not $IsolatedDb) {
                throw 'Concurrent worker integration tests require -IsolatedDb. Otherwise run them serially on the integration worktree after merge.'
            }
            if ($env:REQUIRE_DB -ne '1') {
                throw "Set `$env:REQUIRE_DB = '1' before running integration tests; otherwise live DB tests may silently skip."
            }
            $database = Get-DatabaseIdentity -RawUrl $testDatabaseUrl
            if ($currentClaim.test_scope -ne 'Integration' -or $currentClaim.test_database_fingerprint -cne $database.Fingerprint) {
                throw 'Current issue claim must be acquired with -TestScope Integration while the worker TEST_DATABASE_URL is configured for this exact database identity.'
            }
            foreach ($claim in $otherClaims) {
                if ($claim.test_scope -eq 'Integration' -and $claim.test_database_fingerprint -ceq $database.Fingerprint) {
                    throw "Database identity collision with issue '$($claim.issue_id)'. Parallel writers must use distinct host/port/database targets."
                }
            }
        }
    }
    else {
        if ($TestKind -eq 'Integration') {
            if ($env:REQUIRE_DB -ne '1') {
                throw "Set `$env:REQUIRE_DB = '1' before serialized integration tests."
            }
            if ([string]::IsNullOrWhiteSpace($testDatabaseUrl)) {
                throw 'Serialized integration tests require TEST_DATABASE_URL; DATABASE_URL is never a fallback.'
            }
            if ($claims.Count -gt 0) {
                throw "Serialized integration blocked: $($claims.Count) worker claim(s) remain. Wait for workers to stop and release claims before running migrations/integration tests."
            }
            $null = Get-DatabaseIdentity -RawUrl $testDatabaseUrl
        }
        else {
            if ($env:REQUIRE_DB -eq '1' -or -not [string]::IsNullOrWhiteSpace($env:TEST_DATABASE_URL) -or -not [string]::IsNullOrWhiteSpace($testDatabaseUrl)) {
                throw 'Unit-only integration-worktree preflight requires REQUIRE_DB unset and TEST_DATABASE_URL empty.'
            }
        }
    }

    Write-Output ("PREFLIGHT PASS: role={0}; tests={1}; feature={2}; branch={3}; active_claims={4}; max={5}." -f $Role, $TestKind, $FeatureSlug, $branch, $claims.Count, $Max)
    return
}
catch {
    throw ("PREFLIGHT BLOCKED: {0}" -f $_.Exception.Message)
}

[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)]
    [ValidateSet('Acquire', 'Release', 'Inspect')]
    [string]$Action,

    [Parameter(Mandatory = $true)]
    [ValidatePattern('^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$')]
    [string]$IssueId,

    [ValidatePattern('^[a-z0-9]+(?:-[a-z0-9]+)*$')]
    [string]$AgentId,

    [string]$OwnershipToken,

    [ValidateSet('Unit', 'Integration')]
    [string]$TestScope = 'Unit',

    [ValidateRange(1, 3)]
    [int]$MaxWorkers = 2,

    [string]$RepositoryRoot
)

Set-StrictMode -Version 2.0
$ErrorActionPreference = 'Stop'

function Invoke-GitSafe {
    param([string]$WorkingDirectory, [string[]]$Arguments)
    $previousErrorAction = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try {
        $output = & git -C $WorkingDirectory @Arguments 2>$null
        return [pscustomobject]@{
            ExitCode = [int]$LASTEXITCODE
            Output = @($output)
        }
    }
    finally {
        $ErrorActionPreference = $previousErrorAction
    }
}

function Get-SharedRepositoryRoot {
    param([string]$RequestedRoot)

    if ([string]::IsNullOrWhiteSpace($RequestedRoot)) {
        $candidate = [System.IO.Path]::GetFullPath((Join-Path $PSScriptRoot '..\..\..\..'))
    }
    else {
        $candidate = [System.IO.Path]::GetFullPath($RequestedRoot)
    }

    $topResult = Invoke-GitSafe -WorkingDirectory $candidate -Arguments @('rev-parse', '--show-toplevel')
    if ($topResult.ExitCode -ne 0 -or [string]::IsNullOrWhiteSpace(($topResult.Output | Out-String).Trim())) {
        throw "Cannot resolve a Git worktree at '$candidate'. Run this helper inside a Git worktree."
    }
    $worktreeRoot = [System.IO.Path]::GetFullPath([string]($topResult.Output | Select-Object -First 1))

    $commonResult = Invoke-GitSafe -WorkingDirectory $worktreeRoot -Arguments @('rev-parse', '--git-common-dir')
    if ($commonResult.ExitCode -ne 0 -or [string]::IsNullOrWhiteSpace(($commonResult.Output | Out-String).Trim())) {
        throw 'Cannot resolve the Git common directory; refusing a worktree-local claim lock.'
    }

    $commonPath = [string]($commonResult.Output | Select-Object -First 1)
    if (-not [System.IO.Path]::IsPathRooted($commonPath)) {
        $commonPath = Join-Path $worktreeRoot $commonPath
    }
    $commonPath = [System.IO.Path]::GetFullPath($commonPath)
    $commonDirectory = New-Object -TypeName System.IO.DirectoryInfo -ArgumentList $commonPath
    if ($null -eq $commonDirectory.Parent) {
        throw "Cannot derive the primary worktree root from Git common directory '$commonPath'."
    }

    return $commonDirectory.Parent.FullName
}

function Get-DatabaseFingerprint {
    param([string]$RawUrl)

    if ([string]::IsNullOrWhiteSpace($RawUrl)) {
        throw 'Integration-scoped claims require an explicit TEST_DATABASE_URL.'
    }
    $trimmedUrl = $RawUrl.Trim()

    $uri = $null
    if (-not [System.Uri]::TryCreate($trimmedUrl, [System.UriKind]::Absolute, [ref]$uri)) {
        throw 'Parallel integration claims require an absolute postgres:// or postgresql:// URL. Use serialized integration for other DSN formats.'
    }
    if ($uri.Scheme -notin @('postgres', 'postgresql')) {
        throw 'Parallel integration claims require a postgres:// or postgresql:// URL.'
    }

    $forbiddenQueryKeys = @('host', 'hostaddr', 'port', 'dbname', 'database', 'service', 'servicefile')
    $query = $uri.Query.TrimStart('?')
    if (-not [string]::IsNullOrWhiteSpace($query)) {
        foreach ($pair in ($query -split '&')) {
            if ([string]::IsNullOrWhiteSpace($pair)) { continue }
            $rawKey = ($pair -split '=', 2)[0]
            $decodedKey = [System.Uri]::UnescapeDataString($rawKey).Trim().ToLowerInvariant()
            if ($forbiddenQueryKeys -contains $decodedKey) {
                throw 'Parallel integration claims reject host/port/dbname/database/service query overrides; use a canonical single-target URL or serialized integration.'
            }
        }
    }

    $databaseName = [System.Uri]::UnescapeDataString($uri.AbsolutePath.Trim('/'))
    if ([string]::IsNullOrWhiteSpace($databaseName)) {
        throw 'TEST_DATABASE_URL must identify a database name in its URL path.'
    }

    $hostName = $uri.DnsSafeHost.TrimStart([char]'[').TrimEnd([char]']').ToLowerInvariant()
    if ([string]::IsNullOrWhiteSpace($hostName)) {
        throw 'TEST_DATABASE_URL must identify one database host.'
    }
    $hostIdentity = $hostName
    $parsedIp = $null
    if ($hostName -eq 'localhost' -or ([System.Net.IPAddress]::TryParse($hostName, [ref]$parsedIp) -and [System.Net.IPAddress]::IsLoopback($parsedIp))) {
        $hostIdentity = 'loopback'
    }
    $port = $uri.Port
    if ($port -le 0) {
        $port = 5432
    }

    # Normalize postgres:// and postgresql:// aliases to one canonical scheme token.
    $identity = 'postgres|{0}|{1}|{2}' -f $hostIdentity, $port, $databaseName.ToLowerInvariant()
    $sha = [System.Security.Cryptography.SHA256]::Create()
    try {
        $bytes = [System.Text.Encoding]::UTF8.GetBytes($identity)
        $hash = $sha.ComputeHash($bytes)
        return ([System.BitConverter]::ToString($hash)).Replace('-', '').ToLowerInvariant()
    }
    finally {
        $sha.Dispose()
    }
}

function Get-TokenHash {
    param([string]$Token)
    $sha = [System.Security.Cryptography.SHA256]::Create()
    try {
        $bytes = [System.Text.Encoding]::UTF8.GetBytes($Token)
        $hash = $sha.ComputeHash($bytes)
        return ([System.BitConverter]::ToString($hash)).Replace('-', '').ToLowerInvariant()
    }
    finally {
        $sha.Dispose()
    }
}

$capacityGate = $null

try {
    if ($Action -in @('Acquire', 'Release') -and [string]::IsNullOrWhiteSpace($AgentId)) {
        throw "-AgentId is required for $Action."
    }
    $secondaryDbVars = @('TEST_DATABASE_MAINT_URL', 'TEST_DATABASE_WORKER_URL', 'TEST_MAINT_DATABASE_URL', 'TEST_WORKER_DATABASE_URL')
    $setSecondaryDbVars = @($secondaryDbVars | Where-Object { -not [string]::IsNullOrWhiteSpace([Environment]::GetEnvironmentVariable($_)) })
    if ($Action -eq 'Acquire' -and $TestScope -eq 'Integration') {
        if ([string]::IsNullOrWhiteSpace($env:TEST_DATABASE_URL)) {
            throw 'Integration-scoped claims require TEST_DATABASE_URL in the process environment.'
        }
        if ($env:REQUIRE_DB -ne '1') {
            throw "Set `$env:REQUIRE_DB = '1' before acquiring an Integration-scoped claim."
        }
        if ($setSecondaryDbVars.Count -gt 0) {
            throw ("Parallel Integration-scoped claims forbid secondary DB override env var(s): {0}. Clear them or use serialized integration." -f ($setSecondaryDbVars -join ', '))
        }
    }
    if ($Action -eq 'Acquire' -and $TestScope -eq 'Unit' -and (-not [string]::IsNullOrWhiteSpace($env:TEST_DATABASE_URL) -or $env:REQUIRE_DB -eq '1' -or $setSecondaryDbVars.Count -gt 0)) {
        throw 'Unit-scoped claims require TEST_DATABASE_URL, secondary TEST_*_DATABASE_URL overrides, and REQUIRE_DB unset. Use TestScope Integration for isolated DB work.'
    }

    $sharedRoot = Get-SharedRepositoryRoot -RequestedRoot $RepositoryRoot
    $lockDirectory = Join-Path $sharedRoot '.sixth-sense\work\claims'
    $lockFile = Join-Path $lockDirectory ($IssueId + '.lock.json')
    [System.IO.Directory]::CreateDirectory($lockDirectory) | Out-Null

    # Serialize claim-count + claim-file creation across every linked worktree.
    # FileShare.None is released by Windows when the helper process exits, including crashes.
    $capacityGateFile = Join-Path $lockDirectory '.capacity.gate'
    $capacityGate = $null
    $gateDeadline = [DateTime]::UtcNow.AddSeconds(10)
    while ($null -eq $capacityGate -and [DateTime]::UtcNow -lt $gateDeadline) {
        try {
            $capacityGate = [System.IO.File]::Open(
                $capacityGateFile,
                [System.IO.FileMode]::OpenOrCreate,
                [System.IO.FileAccess]::ReadWrite,
                [System.IO.FileShare]::None
            )
        }
        catch [System.IO.IOException] {
            Start-Sleep -Milliseconds 50
        }
    }
    if ($null -eq $capacityGate) {
        throw 'Timed out waiting for the shared Parallel TDD capacity gate; no claim was changed.'
    }

    if ($Action -eq 'Acquire') {
        $activeClaimFiles = @(Get-ChildItem -LiteralPath $lockDirectory -Filter '*.lock.json' -File)
        $activeClaims = New-Object System.Collections.ArrayList
        foreach ($activeClaimFile in $activeClaimFiles) {
            try {
                $parsedClaim = Get-Content -LiteralPath $activeClaimFile.FullName -Raw | ConvertFrom-Json
            }
            catch {
                throw "Cannot safely enforce the worker cap because claim '$($activeClaimFile.Name)' is unreadable. Fail closed; do not delete it automatically."
            }
            if ($null -eq $parsedClaim -or -not ($parsedClaim -is [System.Management.Automation.PSCustomObject]) -or
                -not ($parsedClaim.PSObject.Properties.Name -contains 'issue_id') -or [string]::IsNullOrWhiteSpace([string]$parsedClaim.issue_id) -or
                -not ($parsedClaim.PSObject.Properties.Name -contains 'agent_id') -or [string]::IsNullOrWhiteSpace([string]$parsedClaim.agent_id)) {
                throw "Cannot safely enforce the worker cap because claim '$($activeClaimFile.Name)' is malformed. Fail closed; do not delete it automatically."
            }
            [void]$activeClaims.Add($parsedClaim)
        }
        if ($activeClaims.Count -ge $MaxWorkers) {
            throw ("CLAIM_CAP_REACHED: {0} worker claim(s) already active; max={1}." -f $activeClaims.Count, $MaxWorkers)
        }

        $tokenBytes = New-Object byte[] 32
        $rng = [System.Security.Cryptography.RandomNumberGenerator]::Create()
        try {
            $rng.GetBytes($tokenBytes)
        }
        finally {
            $rng.Dispose()
        }
        $token = ([System.BitConverter]::ToString($tokenBytes)).Replace('-', '').ToLowerInvariant()

        $databaseFingerprint = $null
        if ($TestScope -eq 'Integration') {
            $databaseFingerprint = Get-DatabaseFingerprint -RawUrl $env:TEST_DATABASE_URL
        }

        $claim = [ordered]@{
            schema_version = 1
            issue_id = $IssueId
            agent_id = $AgentId
            test_scope = $TestScope
            test_database_fingerprint = $databaseFingerprint
            claim_process_pid = $PID
            created_at_utc = [DateTime]::UtcNow.ToString('o')
            ownership_token_sha256 = (Get-TokenHash -Token $token)
        }
        $json = ($claim | ConvertTo-Json -Depth 5) + "`n"
        $utf8 = [System.Text.UTF8Encoding]::new($false)
        $content = $utf8.GetBytes($json)

        $stream = $null
        try {
            $stream = [System.IO.File]::Open(
                $lockFile,
                [System.IO.FileMode]::CreateNew,
                [System.IO.FileAccess]::Write,
                [System.IO.FileShare]::None
            )
            $stream.Write($content, 0, $content.Length)
            $stream.Flush()
        }
        catch [System.IO.IOException] {
            if (Test-Path -LiteralPath $lockFile) {
                $existing = $null
                try {
                    $existing = Get-Content -LiteralPath $lockFile -Raw | ConvertFrom-Json
                }
                catch {
                    throw "CLAIM_CONFLICT: lock '$lockFile' exists but its metadata is unreadable. Fail closed; do not delete it automatically."
                }
                throw ("CLAIM_CONFLICT: issue {0} is claimed by agent '{1}' (scope={2}, created={3})." -f $IssueId, $existing.agent_id, $existing.test_scope, $existing.created_at_utc)
            }
            throw
        }
        finally {
            if ($null -ne $stream) {
                $stream.Dispose()
            }
        }

        $result = [ordered]@{
            status = 'acquired'
            issue_id = $IssueId
            agent_id = $AgentId
            test_scope = $TestScope
            lock_file = $lockFile
            created_at_utc = $claim.created_at_utc
            ownership_token = $token
        }
        $capacityGate.Dispose()
        $capacityGate = $null
        Write-Output ($result | ConvertTo-Json -Compress -Depth 4)
        return
    }

    if (-not (Test-Path -LiteralPath $lockFile -PathType Leaf)) {
        throw "LOCK_NOT_FOUND: no claim exists for issue '$IssueId'."
    }

    $existingClaim = Get-Content -LiteralPath $lockFile -Raw | ConvertFrom-Json

    if ($Action -eq 'Inspect') {
        $safeClaim = [ordered]@{
            schema_version = $existingClaim.schema_version
            issue_id = $existingClaim.issue_id
            agent_id = $existingClaim.agent_id
            test_scope = $existingClaim.test_scope
            test_database_fingerprint = $existingClaim.test_database_fingerprint
            claim_process_pid = $existingClaim.claim_process_pid
            created_at_utc = $existingClaim.created_at_utc
        }
        $capacityGate.Dispose()
        $capacityGate = $null
        Write-Output ($safeClaim | ConvertTo-Json -Compress -Depth 4)
        return
    }

    if ([string]::IsNullOrWhiteSpace($OwnershipToken)) {
        throw '-OwnershipToken is required for Release.'
    }
    if ($existingClaim.issue_id -cne $IssueId -or $existingClaim.agent_id -cne $AgentId) {
        throw 'OWNERSHIP_MISMATCH: issue or agent identity does not match the lock.'
    }
    if ((Get-TokenHash -Token $OwnershipToken) -cne [string]$existingClaim.ownership_token_sha256) {
        throw 'OWNERSHIP_MISMATCH: ownership token does not match the claim.'
    }

    Remove-Item -LiteralPath $lockFile -Force
    $capacityGate.Dispose()
    $capacityGate = $null
    Write-Output (([ordered]@{ status = 'released'; issue_id = $IssueId; agent_id = $AgentId }) | ConvertTo-Json -Compress)
    return
}
catch {
    if ($null -ne $capacityGate) {
        $capacityGate.Dispose()
        $capacityGate = $null
    }
    throw ("CLAIM_LOCK_ERROR: {0}" -f $_.Exception.Message)
}

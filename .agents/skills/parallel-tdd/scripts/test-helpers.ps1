[CmdletBinding()]
param()

Set-StrictMode -Version 2.0
$ErrorActionPreference = 'Stop'

if ($PSVersionTable.PSVersion.Major -ne 5 -or $PSVersionTable.PSVersion.Minor -ne 1) {
    throw "Run this test harness in Windows PowerShell 5.1. Detected $($PSVersionTable.PSVersion)."
}

function Assert-True {
    param([bool]$Condition, [string]$Message)
    if (-not $Condition) { throw "ASSERTION FAILED: $Message" }
}

function New-ChildProcess {
    param([string]$ScriptPath, [string[]]$ScriptArguments)

    $quotedArguments = @()
    foreach ($argument in $ScriptArguments) {
        if ($argument -match '[\s"]') {
            $quotedArguments += ('"' + $argument.Replace('"', '\"') + '"')
        }
        else {
            $quotedArguments += $argument
        }
    }

    $startInfo = New-Object System.Diagnostics.ProcessStartInfo
    $startInfo.FileName = Join-Path $PSHOME 'powershell.exe'
    $startInfo.Arguments = ('-NoProfile -NonInteractive -ExecutionPolicy Bypass -File "{0}" {1}' -f $ScriptPath, ($quotedArguments -join ' '))
    $startInfo.UseShellExecute = $false
    $startInfo.CreateNoWindow = $true
    $startInfo.RedirectStandardOutput = $true
    $startInfo.RedirectStandardError = $true

    $process = New-Object System.Diagnostics.Process
    $process.StartInfo = $startInfo
    if (-not $process.Start()) { throw "Failed to start child PowerShell process for '$ScriptPath'." }
    return $process
}

function Invoke-ChildScript {
    param(
        [string]$ScriptPath,
        [string[]]$ScriptArguments
    )

    # Convert CLI-style argument array into a hashtable for in-process splatting.
    # Running sequential checks in-process also proves the helpers never call 'exit'.
    $namedParams = @{}
    for ($i = 0; $i -lt $ScriptArguments.Count; $i++) {
        $arg = $ScriptArguments[$i]
        if ($arg.StartsWith('-')) {
            $paramName = $arg.Substring(1)
            if (($i + 1) -lt $ScriptArguments.Count -and -not $ScriptArguments[$i + 1].StartsWith('-')) {
                $namedParams[$paramName] = $ScriptArguments[$i + 1]
                $i++
            }
            else {
                $namedParams[$paramName] = $true
            }
        }
    }

    try {
        $output = & $ScriptPath @namedParams
        $stdout = ($output | Out-String)
        return [pscustomobject]@{
            ExitCode = 0
            StdOut = $stdout
            StdErr = ''
        }
    }
    catch {
        return [pscustomobject]@{
            ExitCode = 1
            StdOut = ''
            StdErr = $_.Exception.Message
        }
    }
}

function Invoke-Git {
    param([string]$WorkingDirectory, [string[]]$Arguments)
    $previousErrorAction = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try {
        $output = & git -C $WorkingDirectory @Arguments 2>&1
    }
    finally {
        $ErrorActionPreference = $previousErrorAction
    }
    if ($LASTEXITCODE -ne 0) {
        throw "git $($Arguments -join ' ') failed in '$WorkingDirectory': $($output | Out-String)"
    }
    return $output
}

$scriptDirectory = $PSScriptRoot
$claimScript = Join-Path $scriptDirectory 'claim-lock.ps1'
$preflightScript = Join-Path $scriptDirectory 'preflight.ps1'
$tempRoot = Join-Path $env:TEMP ('sixth-sense-claim-test-' + [Guid]::NewGuid().ToString('N'))
[System.IO.Directory]::CreateDirectory($tempRoot) | Out-Null
$repoRoot = Join-Path $tempRoot 'repo'
$lockRoot = Join-Path $repoRoot '.sixth-sense\work\claims'
$gateFile = Join-Path $tempRoot 'start.signal'
$capacityGateFile = $null
$readyA = Join-Path $tempRoot 'agent-a.ready'
$readyB = Join-Path $tempRoot 'agent-b.ready'
$workerScript = Join-Path $tempRoot 'contender.ps1'

$originalTestDatabaseUrl = $env:TEST_DATABASE_URL
$originalRequireDb = $env:REQUIRE_DB
$originalAllowRemoteTestDb = $env:ALLOW_REMOTE_TEST_DB
$originalTestDatabaseAllowlist = $env:TEST_DATABASE_ALLOWLIST
$originalTestDatabaseMaintUrl = $env:TEST_DATABASE_MAINT_URL
$originalTestDatabaseWorkerUrl = $env:TEST_DATABASE_WORKER_URL
$originalTestMaintDatabaseUrl = $env:TEST_MAINT_DATABASE_URL
$originalTestWorkerDatabaseUrl = $env:TEST_WORKER_DATABASE_URL
$processA = $null
$processB = $null
$processC = $null

try {
    # Initialize a disposable Git repository. All claims use its canonical .sixth-sense/work/claims path.
    [System.IO.Directory]::CreateDirectory($repoRoot) | Out-Null
    Invoke-Git -WorkingDirectory $repoRoot -Arguments @('init') | Out-Null
    Invoke-Git -WorkingDirectory $repoRoot -Arguments @('config', 'user.name', 'Sixth Sense Test') | Out-Null
    Invoke-Git -WorkingDirectory $repoRoot -Arguments @('config', 'user.email', 'sixth-sense-test@example.invalid') | Out-Null
    Set-Content -LiteralPath (Join-Path $repoRoot 'README.md') -Value 'Disposable helper test repository.' -Encoding ASCII
    Invoke-Git -WorkingDirectory $repoRoot -Arguments @('add', 'README.md') | Out-Null
    Invoke-Git -WorkingDirectory $repoRoot -Arguments @('commit', '-m', 'test fixture') | Out-Null
    $baseBranch = (Invoke-Git -WorkingDirectory $repoRoot -Arguments @('branch', '--show-current') | Out-String).Trim()

    $env:TEST_DATABASE_URL = ''
    $env:REQUIRE_DB = ''
    $env:ALLOW_REMOTE_TEST_DB = ''
    $env:TEST_DATABASE_ALLOWLIST = ''
    $env:TEST_DATABASE_MAINT_URL = ''
    $env:TEST_DATABASE_WORKER_URL = ''
    $env:TEST_MAINT_DATABASE_URL = ''
    $env:TEST_WORKER_DATABASE_URL = ''

    # Prove two independent Windows PowerShell processes contend for one CreateNew lock.
    $workerBody = @'
param(
    [string]$ClaimScript,
    [string]$RepositoryRoot,
    [string]$IssueId,
    [string]$AgentId,
    [string]$GateFile,
    [string]$ReadyFile,
    [int]$MaxWorkers = 2
)
$ErrorActionPreference = 'Stop'
Set-Content -LiteralPath $ReadyFile -Value 'ready' -Encoding ASCII
while (-not (Test-Path -LiteralPath $GateFile)) { Start-Sleep -Milliseconds 5 }
& $ClaimScript -Action Acquire -IssueId $IssueId -AgentId $AgentId -MaxWorkers $MaxWorkers -RepositoryRoot $RepositoryRoot
'@
    Set-Content -LiteralPath $workerScript -Value $workerBody -Encoding UTF8

    $commonArgs = @(
        '-ClaimScript', $claimScript,
        '-RepositoryRoot', $repoRoot,
        '-IssueId', 'SS-9001',
        '-GateFile', $gateFile
    )
    $agentAArgs = $commonArgs + @('-AgentId', 'agent-a', '-ReadyFile', $readyA)
    $agentBArgs = $commonArgs + @('-AgentId', 'agent-b', '-ReadyFile', $readyB)

    $processA = New-ChildProcess -ScriptPath $workerScript -ScriptArguments $agentAArgs
    $processB = New-ChildProcess -ScriptPath $workerScript -ScriptArguments $agentBArgs
    $stdoutATask = $processA.StandardOutput.ReadToEndAsync()
    $stderrATask = $processA.StandardError.ReadToEndAsync()
    $stdoutBTask = $processB.StandardOutput.ReadToEndAsync()
    $stderrBTask = $processB.StandardError.ReadToEndAsync()
    $readyDeadline = [DateTime]::UtcNow.AddSeconds(30)
    while ((-not (Test-Path -LiteralPath $readyA)) -or (-not (Test-Path -LiteralPath $readyB))) {
        if ([DateTime]::UtcNow -ge $readyDeadline) { throw 'Both contender processes did not reach the start barrier.' }
        Start-Sleep -Milliseconds 10
    }
    Set-Content -LiteralPath $gateFile -Value 'go' -Encoding ASCII

    if (-not $processA.WaitForExit(45000)) { $processA.Kill(); throw 'Agent A claim process timed out.' }
    if (-not $processB.WaitForExit(45000)) { $processB.Kill(); throw 'Agent B claim process timed out.' }

    $stdoutA = $stdoutATask.GetAwaiter().GetResult()
    $stderrA = $stderrATask.GetAwaiter().GetResult()
    $stdoutB = $stdoutBTask.GetAwaiter().GetResult()
    $stderrB = $stderrBTask.GetAwaiter().GetResult()
    $codes = @([int]$processA.ExitCode, [int]$processB.ExitCode)
    $codes = @($codes | Sort-Object)
    Assert-True ($codes.Count -eq 2 -and $codes[0] -eq 0 -and $codes[1] -ne 0) 'Exactly one concurrent claim must succeed; the other must fail closed.'

    $winningOutput = if ($processA.ExitCode -eq 0) { $stdoutA } else { $stdoutB }
    $winningClaim = $winningOutput | ConvertFrom-Json
    Assert-True ($winningClaim.status -eq 'acquired') 'Winning claimant must receive an acquired result.'
    Assert-True (-not [string]::IsNullOrWhiteSpace($winningClaim.ownership_token)) 'Winning claimant must receive an ownership token.'

    $wrongRelease = Invoke-ChildScript -ScriptPath $claimScript -ScriptArguments @(
        '-Action', 'Release', '-IssueId', 'SS-9001',
        '-AgentId', [string]$winningClaim.agent_id,
        '-OwnershipToken', 'not-the-owner-token',
        '-RepositoryRoot', $repoRoot
    )
    Assert-True ($wrongRelease.ExitCode -ne 0) 'Wrong ownership token must be rejected.'

    $correctRelease = Invoke-ChildScript -ScriptPath $claimScript -ScriptArguments @(
        '-Action', 'Release', '-IssueId', 'SS-9001',
        '-AgentId', [string]$winningClaim.agent_id,
        '-OwnershipToken', [string]$winningClaim.ownership_token,
        '-RepositoryRoot', $repoRoot
    )
    Assert-True ($correctRelease.ExitCode -eq 0) ("Correct owner release failed: $($correctRelease.StdOut) $($correctRelease.StdErr)")
    Assert-True (-not (Test-Path -LiteralPath (Join-Path $lockRoot 'SS-9001.lock.json'))) 'Successful release must remove the claim file.'
    $processA.Dispose()
    $processB.Dispose()
    $processA = $null
    $processB = $null
    Write-Output 'PASS: concurrent FileMode.CreateNew claim contention (one winner, one conflict).'
    Write-Output 'PASS: incorrect owner token is rejected; correct owner releases the claim.'

    # Prove the hard worker cap under simultaneous, distinct-issue acquisitions.
    $capacityGateFile = Join-Path $tempRoot 'capacity.start'
    $capacityReadyA = Join-Path $tempRoot 'capacity-a.ready'
    $capacityReadyB = Join-Path $tempRoot 'capacity-b.ready'
    $capacityReadyC = Join-Path $tempRoot 'capacity-c.ready'
    $capacityBaseArgs = @(
        '-ClaimScript', $claimScript,
        '-RepositoryRoot', $repoRoot,
        '-GateFile', $capacityGateFile,
        '-MaxWorkers', '2'
    )
    $processA = New-ChildProcess -ScriptPath $workerScript -ScriptArguments ($capacityBaseArgs + @('-IssueId', 'SS-9002', '-AgentId', 'agent-a', '-ReadyFile', $capacityReadyA))
    $processB = New-ChildProcess -ScriptPath $workerScript -ScriptArguments ($capacityBaseArgs + @('-IssueId', 'SS-9003', '-AgentId', 'agent-b', '-ReadyFile', $capacityReadyB))
    $processC = New-ChildProcess -ScriptPath $workerScript -ScriptArguments ($capacityBaseArgs + @('-IssueId', 'SS-9004', '-AgentId', 'agent-c', '-ReadyFile', $capacityReadyC))
    $capacityPipes = @(
        [pscustomobject]@{ Process = $processA; StdOutTask = $processA.StandardOutput.ReadToEndAsync(); StdErrTask = $processA.StandardError.ReadToEndAsync() },
        [pscustomobject]@{ Process = $processB; StdOutTask = $processB.StandardOutput.ReadToEndAsync(); StdErrTask = $processB.StandardError.ReadToEndAsync() },
        [pscustomobject]@{ Process = $processC; StdOutTask = $processC.StandardOutput.ReadToEndAsync(); StdErrTask = $processC.StandardError.ReadToEndAsync() }
    )
    $capacityReadyDeadline = [DateTime]::UtcNow.AddSeconds(30)
    while ((-not (Test-Path -LiteralPath $capacityReadyA)) -or (-not (Test-Path -LiteralPath $capacityReadyB)) -or (-not (Test-Path -LiteralPath $capacityReadyC))) {
        if ([DateTime]::UtcNow -ge $capacityReadyDeadline) { throw 'All three capacity contenders did not reach the start barrier.' }
        Start-Sleep -Milliseconds 10
    }
    Set-Content -LiteralPath $capacityGateFile -Value 'go' -Encoding ASCII

    foreach ($entry in $capacityPipes) {
        if (-not $entry.Process.WaitForExit(45000)) { $entry.Process.Kill(); throw 'A capacity contender timed out.' }
    }
    $capacitySucceeded = @($capacityPipes | Where-Object { [int]$_.Process.ExitCode -eq 0 }).Count
    $capacityFailed = @($capacityPipes | Where-Object { [int]$_.Process.ExitCode -ne 0 }).Count
    Assert-True ($capacitySucceeded -eq 2 -and $capacityFailed -eq 1) ("Exactly two unique issue claims must succeed under --max 2; the third must fail closed. Got succeeded=$capacitySucceeded, failed=$capacityFailed.")

    foreach ($entry in $capacityPipes) {
        $claimOutput = $entry.StdOutTask.GetAwaiter().GetResult()
        $null = $entry.StdErrTask.GetAwaiter().GetResult()
        if ($entry.Process.ExitCode -eq 0) {
            $capacityClaim = $claimOutput | ConvertFrom-Json
            $capacityRelease = Invoke-ChildScript -ScriptPath $claimScript -ScriptArguments @(
                '-Action', 'Release', '-IssueId', [string]$capacityClaim.issue_id,
                '-AgentId', [string]$capacityClaim.agent_id,
                '-OwnershipToken', [string]$capacityClaim.ownership_token,
                '-RepositoryRoot', $repoRoot
            )
            Assert-True ($capacityRelease.ExitCode -eq 0) ("Could not release capacity test claim '$($capacityClaim.issue_id)'.")
        }
    }
    Write-Output 'PASS: three simultaneous unique issue claims cannot exceed the atomic --max 2 worker cap.'

    # Build linked worktrees to exercise real branch/path and DB preflight rules.
    $feature = 'sample-feature'
    $featureRoot = Join-Path $repoRoot ('.worktrees\' + $feature)
    [System.IO.Directory]::CreateDirectory($featureRoot) | Out-Null
    $integrationPath = Join-Path $featureRoot 'integration'
    $workerAPath = Join-Path $featureRoot 'agent-a'
    $workerBPath = Join-Path $featureRoot 'agent-b'
    Invoke-Git -WorkingDirectory $repoRoot -Arguments @('worktree', 'add', '-b', ('feature/' + $feature), $integrationPath, $baseBranch) | Out-Null
    Invoke-Git -WorkingDirectory $repoRoot -Arguments @('worktree', 'add', '-b', ('agent/' + $feature + '/agent-a'), $workerAPath, ('feature/' + $feature)) | Out-Null
    Invoke-Git -WorkingDirectory $repoRoot -Arguments @('worktree', 'add', '-b', ('agent/' + $feature + '/agent-b'), $workerBPath, ('feature/' + $feature)) | Out-Null

    $env:TEST_DATABASE_URL = ''
    $env:REQUIRE_DB = ''
    $env:ALLOW_REMOTE_TEST_DB = ''
    $env:TEST_DATABASE_ALLOWLIST = ''
    $env:TEST_DATABASE_MAINT_URL = ''
    $env:TEST_DATABASE_WORKER_URL = ''
    $env:TEST_MAINT_DATABASE_URL = ''
    $env:TEST_WORKER_DATABASE_URL = ''

    $unitAcquire = Invoke-ChildScript -ScriptPath $claimScript -ScriptArguments @(
        '-Action', 'Acquire', '-IssueId', 'SS-9005', '-AgentId', 'agent-a',
        '-RepositoryRoot', $workerAPath
    )
    Assert-True ($unitAcquire.ExitCode -eq 0) ("Unit claim failed: $($unitAcquire.StdOut) $($unitAcquire.StdErr)")
    $unitClaim = $unitAcquire.StdOut | ConvertFrom-Json
    $unitPreflight = Invoke-ChildScript -ScriptPath $preflightScript -ScriptArguments @(
        '-Role', 'Worker', '-TestKind', 'Unit', '-FeatureSlug', $feature,
        '-AgentId', 'agent-a', '-IssueId', 'SS-9005', '-Max', '2',
        '-RepositoryRoot', $workerAPath
    )
    Assert-True ($unitPreflight.ExitCode -eq 0) ("Unit worker preflight failed: $($unitPreflight.StdOut) $($unitPreflight.StdErr)")
    $unitRelease = Invoke-ChildScript -ScriptPath $claimScript -ScriptArguments @(
        '-Action', 'Release', '-IssueId', 'SS-9005', '-AgentId', 'agent-a',
        '-OwnershipToken', [string]$unitClaim.ownership_token,
        '-RepositoryRoot', $workerAPath
    )
    Assert-True ($unitRelease.ExitCode -eq 0) 'Unit worker claim release failed.'
    Write-Output 'PASS: Worker preflight validates registered worktree, branch, and atomic issue ownership.'

    # The default testutil allowlist contains these two local disposable database names.
    $databaseA = 'postgres://127.0.0.1:5432/pg_test?sslmode=disable'
    $databaseB = 'postgres://127.0.0.1:5432/pg_cashflow_test?sslmode=disable'
    $env:REQUIRE_DB = '1'
    $env:TEST_DATABASE_URL = $databaseA

    $dbClaimAResult = Invoke-ChildScript -ScriptPath $claimScript -ScriptArguments @(
        '-Action', 'Acquire', '-IssueId', 'SS-9006', '-AgentId', 'agent-a',
        '-TestScope', 'Integration',
        '-RepositoryRoot', $workerAPath
    )
    Assert-True ($dbClaimAResult.ExitCode -eq 0) ("Isolated DB claim A failed: $($dbClaimAResult.StdOut) $($dbClaimAResult.StdErr)")
    $dbClaimA = $dbClaimAResult.StdOut | ConvertFrom-Json
    $dbLockContent = Get-Content -LiteralPath $dbClaimA.lock_file -Raw
    Assert-True ($dbLockContent -match '"test_database_fingerprint"\s*:\s*"[0-9a-f]{64}"') 'Integration lock must persist a SHA-256 database fingerprint.'
    Assert-True ($dbLockContent -notmatch 'postgres://|127\.0\.0\.1:5432|localhost:5432|TEST_DATABASE_URL') 'Integration lock must never persist the raw URL or credentials.'
    $env:TEST_DATABASE_URL = $databaseB
    $mismatchedDbPreflight = Invoke-ChildScript -ScriptPath $preflightScript -ScriptArguments @(
        '-Role', 'Worker', '-TestKind', 'Integration', '-IsolatedDb',
        '-FeatureSlug', $feature, '-AgentId', 'agent-a', '-IssueId', 'SS-9006',
        '-Max', '2', '-RepositoryRoot', $workerAPath
    )
    Assert-True ($mismatchedDbPreflight.ExitCode -ne 0) 'Preflight must reject a worker whose TEST_DATABASE_URL no longer matches its acquired claim fingerprint.'

    $env:TEST_DATABASE_URL = $databaseA
    $dbPreflightA = Invoke-ChildScript -ScriptPath $preflightScript -ScriptArguments @(
        '-Role', 'Worker', '-TestKind', 'Integration', '-IsolatedDb',
        '-FeatureSlug', $feature, '-AgentId', 'agent-a', '-IssueId', 'SS-9006',
        '-Max', '2', '-RepositoryRoot', $workerAPath
    )
    Assert-True ($dbPreflightA.ExitCode -eq 0) ("Isolated DB preflight A failed: $($dbPreflightA.StdOut) $($dbPreflightA.StdErr)")

    $databaseAliasA = 'postgresql://localhost:5432/pg_test?sslmode=disable'
    $env:TEST_DATABASE_URL = $databaseAliasA
    $duplicateDbClaim = Invoke-ChildScript -ScriptPath $claimScript -ScriptArguments @(
        '-Action', 'Acquire', '-IssueId', 'SS-9007', '-AgentId', 'agent-b',
        '-TestScope', 'Integration',
        '-RepositoryRoot', $workerBPath
    )
    Assert-True ($duplicateDbClaim.ExitCode -eq 0) 'Second issue claim creation should succeed before target identity is checked.'
    $duplicateDbClaimData = $duplicateDbClaim.StdOut | ConvertFrom-Json
    $duplicateDbPreflight = Invoke-ChildScript -ScriptPath $preflightScript -ScriptArguments @(
        '-Role', 'Worker', '-TestKind', 'Integration', '-IsolatedDb',
        '-FeatureSlug', $feature, '-AgentId', 'agent-b', '-IssueId', 'SS-9007',
        '-Max', '2', '-RepositoryRoot', $workerBPath
    )
    Assert-True ($duplicateDbPreflight.ExitCode -ne 0) 'Preflight must reject two integration workers targeting the same DB identity.'
    $releaseDuplicate = Invoke-ChildScript -ScriptPath $claimScript -ScriptArguments @(
        '-Action', 'Release', '-IssueId', 'SS-9007', '-AgentId', 'agent-b',
        '-OwnershipToken', [string]$duplicateDbClaimData.ownership_token,
        '-RepositoryRoot', $workerBPath
    )
    Assert-True ($releaseDuplicate.ExitCode -eq 0) 'Duplicate-target test claim cleanup failed.'

    $env:TEST_DATABASE_URL = $databaseB
    $distinctDbClaim = Invoke-ChildScript -ScriptPath $claimScript -ScriptArguments @(
        '-Action', 'Acquire', '-IssueId', 'SS-9007', '-AgentId', 'agent-b',
        '-TestScope', 'Integration',
        '-RepositoryRoot', $workerBPath
    )
    Assert-True ($distinctDbClaim.ExitCode -eq 0) 'Distinct database claim creation failed.'
    $distinctDbClaimData = $distinctDbClaim.StdOut | ConvertFrom-Json
    $distinctDbPreflight = Invoke-ChildScript -ScriptPath $preflightScript -ScriptArguments @(
        '-Role', 'Worker', '-TestKind', 'Integration', '-IsolatedDb',
        '-FeatureSlug', $feature, '-AgentId', 'agent-b', '-IssueId', 'SS-9007',
        '-Max', '2', '-RepositoryRoot', $workerBPath
    )
    Assert-True ($distinctDbPreflight.ExitCode -eq 0) ("Distinct DB preflight failed: $($distinctDbPreflight.StdOut) $($distinctDbPreflight.StdErr)")
    Write-Output 'PASS: integration claim stores only a SHA-256 database fingerprint, never the raw URL or credentials.'
    Write-Output 'PASS: parallel integration preflight normalizes localhost/127.0.0.1 aliases, rejects a shared DB identity, and permits distinct allowlisted DBs.'

    $env:TEST_DATABASE_URL = $databaseA
    $serialBlocked = Invoke-ChildScript -ScriptPath $preflightScript -ScriptArguments @(
        '-Role', 'Integration', '-TestKind', 'Integration', '-FeatureSlug', $feature,
        '-RepositoryRoot', $integrationPath
    )
    Assert-True ($serialBlocked.ExitCode -ne 0) 'Serialized integration preflight must block while worker claims remain.'

    $releaseDbA = Invoke-ChildScript -ScriptPath $claimScript -ScriptArguments @(
        '-Action', 'Release', '-IssueId', 'SS-9006', '-AgentId', 'agent-a',
        '-OwnershipToken', [string]$dbClaimA.ownership_token,
        '-RepositoryRoot', $workerAPath
    )
    $releaseDbB = Invoke-ChildScript -ScriptPath $claimScript -ScriptArguments @(
        '-Action', 'Release', '-IssueId', 'SS-9007', '-AgentId', 'agent-b',
        '-OwnershipToken', [string]$distinctDbClaimData.ownership_token,
        '-RepositoryRoot', $workerBPath
    )
    Assert-True ($releaseDbA.ExitCode -eq 0 -and $releaseDbB.ExitCode -eq 0) 'Integration claim cleanup failed.'

    $env:TEST_DATABASE_URL = $databaseA
    $serialPreflight = Invoke-ChildScript -ScriptPath $preflightScript -ScriptArguments @(
        '-Role', 'Integration', '-TestKind', 'Integration', '-FeatureSlug', $feature,
        '-RepositoryRoot', $integrationPath
    )
    Assert-True ($serialPreflight.ExitCode -eq 0) ("Serialized integration preflight failed: $($serialPreflight.StdOut) $($serialPreflight.StdErr)")
    Write-Output 'PASS: serialized integration preflight blocks active workers and passes after all claims release.'

    $invalidCap = Invoke-ChildScript -ScriptPath $preflightScript -ScriptArguments @(
        '-Role', 'Worker', '-TestKind', 'Unit', '-FeatureSlug', $feature,
        '-AgentId', 'agent-a', '-IssueId', 'SS-9008', '-Max', '4',
        '-RepositoryRoot', $workerAPath
    )
    Assert-True ($invalidCap.ExitCode -ne 0) 'Preflight must reject a concurrency cap above 3.'
    $invalidClaimCap = Invoke-ChildScript -ScriptPath $claimScript -ScriptArguments @(
        '-Action', 'Acquire', '-IssueId', 'SS-9009', '-AgentId', 'agent-a',
        '-MaxWorkers', '4', '-RepositoryRoot', $workerAPath
    )
    Assert-True ($invalidClaimCap.ExitCode -ne 0) 'Claim acquisition must reject a concurrency cap above 3.'
    Write-Output 'PASS: both preflight and atomic acquisition reject --max values above the hard cap of 3.'

    # Regression checks for query overrides, secondary DB env vars, AgentId parity, canonical IssueId, and corrupt [] lock files.
    $env:REQUIRE_DB = '1'
    foreach ($badUrl in @(
        'postgres://127.0.0.1:5432/pg_test?database=pg_cashflow_test',
        'postgres://127.0.0.1:5432/pg_test?%64bname=pg_cashflow_test'
    )) {
        $env:TEST_DATABASE_URL = $badUrl
        $badQueryClaim = Invoke-ChildScript -ScriptPath $claimScript -ScriptArguments @(
            '-Action', 'Acquire', '-IssueId', 'SS-9010', '-AgentId', 'agent-a',
            '-TestScope', 'Integration', '-RepositoryRoot', $workerAPath
        )
        Assert-True ($badQueryClaim.ExitCode -ne 0) ("claim-lock.ps1 must reject override URL: $badUrl")
    }

    $env:TEST_DATABASE_URL = $databaseA
    $env:TEST_DATABASE_MAINT_URL = $databaseB
    $secondaryEnvClaim = Invoke-ChildScript -ScriptPath $claimScript -ScriptArguments @(
        '-Action', 'Acquire', '-IssueId', 'SS-9011', '-AgentId', 'agent-a',
        '-TestScope', 'Integration', '-RepositoryRoot', $workerAPath
    )
    Assert-True ($secondaryEnvClaim.ExitCode -ne 0) 'Parallel Integration claim must reject secondary TEST_DATABASE_MAINT_URL overrides.'
    $env:TEST_DATABASE_MAINT_URL = ''
    $env:TEST_DATABASE_URL = ''
    $env:REQUIRE_DB = ''

    $badAgentClaim = Invoke-ChildScript -ScriptPath $claimScript -ScriptArguments @(
        '-Action', 'Acquire', '-IssueId', 'SS-9012', '-AgentId', 'Agent_1',
        '-RepositoryRoot', $workerAPath
    )
    Assert-True ($badAgentClaim.ExitCode -ne 0) 'claim-lock.ps1 must reject non-kebab-case AgentId values to match preflight.ps1.'

    foreach ($badIssueId in @('SS-1', 'ss-0001', 'SS-00001', 'SS-TEST-LOCK', "SS-0001`n")) {
        $badIdClaim = Invoke-ChildScript -ScriptPath $claimScript -ScriptArguments @(
            '-Action', 'Acquire', '-IssueId', $badIssueId, '-AgentId', 'agent-a',
            '-RepositoryRoot', $workerAPath
        )
        Assert-True ($badIdClaim.ExitCode -ne 0 -and $badIdClaim.StdErr -match "parameter 'IssueId'") ("claim-lock.ps1 must reject non-canonical IssueId '$badIssueId' during parameter validation.")
        $badIdPreflight = Invoke-ChildScript -ScriptPath $preflightScript -ScriptArguments @(
            '-Role', 'Worker', '-TestKind', 'Unit', '-FeatureSlug', $feature,
            '-AgentId', 'agent-a', '-IssueId', $badIssueId, '-Max', '2',
            '-RepositoryRoot', $workerAPath
        )
        Assert-True ($badIdPreflight.ExitCode -ne 0 -and $badIdPreflight.StdErr -match "parameter 'IssueId'") ("preflight.ps1 must reject non-canonical IssueId '$badIssueId' during parameter validation.")
    }
    $locksAfterBadIds = @(Get-ChildItem -LiteralPath $lockRoot -Filter '*.lock.json' -File -ErrorAction SilentlyContinue)
    Assert-True ($locksAfterBadIds.Count -eq 0) ("Rejected non-canonical IssueIds must create zero lock files; found $($locksAfterBadIds.Count).")
    Write-Output 'PASS: non-canonical IssueIds (SS-1, ss-0001, SS-00001, SS-TEST-LOCK, trailing LF) are rejected by both helpers with zero lock files created.'

    $corruptLockPath = Join-Path $lockRoot 'SS-9013.lock.json'
    foreach ($malformedPayload in @('[]', '{"issue_id":"ss-0001","agent_id":"agent-a"}', '{"issue_id":"SS-0001\n","agent_id":"agent-a"}')) {
        Set-Content -LiteralPath $corruptLockPath -Value $malformedPayload -Encoding ASCII
        try {
            $corruptAcquire = Invoke-ChildScript -ScriptPath $claimScript -ScriptArguments @(
                '-Action', 'Acquire', '-IssueId', 'SS-9014', '-AgentId', 'agent-a',
                '-RepositoryRoot', $workerAPath
            )
            Assert-True ($corruptAcquire.ExitCode -ne 0) ("claim-lock.ps1 must fail closed on malformed lock payload: $malformedPayload")
            $corruptPreflight = Invoke-ChildScript -ScriptPath $preflightScript -ScriptArguments @(
                '-Role', 'Worker', '-TestKind', 'Unit', '-FeatureSlug', $feature,
                '-AgentId', 'agent-a', '-IssueId', 'SS-9014', '-Max', '2',
                '-RepositoryRoot', $workerAPath
            )
            Assert-True ($corruptPreflight.ExitCode -ne 0 -and $corruptPreflight.StdErr -match 'malformed') ("preflight.ps1 must fail closed on malformed lock payload: $malformedPayload")
        }
        finally {
            Remove-Item -LiteralPath $corruptLockPath -Force -ErrorAction SilentlyContinue
        }
    }
    Write-Output 'PASS: query overrides (?database=, ?%64bname=), secondary DB env vars, bad AgentId, and malformed lock payloads ([], non-canonical issue_id, trailing LF) all fail closed.'
}
finally {
    foreach ($barrier in @($gateFile, $capacityGateFile)) {
        if (-not [string]::IsNullOrWhiteSpace($barrier) -and -not (Test-Path -LiteralPath $barrier)) {
            try { Set-Content -LiteralPath $barrier -Value 'cleanup' -Encoding ASCII } catch { }
        }
    }
    foreach ($child in @($processA, $processB, $processC)) {
        if ($null -ne $child) {
            try {
                if (-not $child.HasExited -and -not $child.WaitForExit(1000)) {
                    $child.Kill()
                    $null = $child.WaitForExit(2000)
                }
            }
            catch { }
            try { $child.Dispose() } catch { }
        }
    }

    $env:TEST_DATABASE_URL = $originalTestDatabaseUrl
    $env:REQUIRE_DB = $originalRequireDb
    $env:ALLOW_REMOTE_TEST_DB = $originalAllowRemoteTestDb
    $env:TEST_DATABASE_ALLOWLIST = $originalTestDatabaseAllowlist
    $env:TEST_DATABASE_MAINT_URL = $originalTestDatabaseMaintUrl
    $env:TEST_DATABASE_WORKER_URL = $originalTestDatabaseWorkerUrl
    $env:TEST_MAINT_DATABASE_URL = $originalTestMaintDatabaseUrl
    $env:TEST_WORKER_DATABASE_URL = $originalTestWorkerDatabaseUrl

    if (Test-Path -LiteralPath $tempRoot) {
        Remove-Item -LiteralPath $tempRoot -Recurse -Force -ErrorAction SilentlyContinue
    }
}

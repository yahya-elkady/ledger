# Runs the whole load test (about 4 minutes after images are built):
#   powershell -ExecutionPolicy Bypass -File loadtest\run.ps1
# Uses its own Compose project, so it only ever removes its own containers/volumes.
param([int]$Vus = 50, [int]$Copies = 10, [switch]$SkipIntegration)

Set-Location (Split-Path $PSScriptRoot -Parent)
$out = "loadtest\results"
New-Item -ItemType Directory -Force $out | Out-Null
$dc = @("compose", "-p", "ledger-loadtest", "--env-file", "loadtest/loadtest.env",
        "-f", "docker-compose.yml", "-f", "loadtest/docker-compose.loadtest.yml")
function Assert-Ok($what) { if ($LASTEXITCODE -ne 0) { throw "$what failed (exit $LASTEXITCODE)" } }

docker info --format "Docker {{.ServerVersion}}, {{.NCPU}} CPUs, {{.MemTotal}} bytes RAM, {{.OperatingSystem}}" | Tee-Object "$out\docker.txt"
Assert-Ok "Docker (is Docker Desktop running?)"

$cpu = Get-CimInstance Win32_Processor; $cs = Get-CimInstance Win32_ComputerSystem; $os = Get-CimInstance Win32_OperatingSystem
@("CPU: $($cpu.Name.Trim()) ($($cpu.NumberOfCores) cores / $($cpu.NumberOfLogicalProcessors) threads)",
  "RAM: $([math]::Round($cs.TotalPhysicalMemory/1GB,1)) GB ($([math]::Round($os.FreePhysicalMemory/1MB,1)) GB free at start)",
  "OS: $($os.Caption) $($os.Version)") | Tee-Object "$out\machine.txt"

$sampler = $null
try {
    docker @dc up -d --build; Assert-Ok "Starting the stack"
    docker @dc exec -T postgres psql -U postgres -d payments -c "CREATE EXTENSION IF NOT EXISTS pg_stat_statements"
    Assert-Ok "pg_stat_statements"

    # Isolation: the mock must be reachable (control), the internet must not be.
    docker @dc exec -T postgres wget -q -T 3 -O /dev/null http://mock:8081/__mock/stats; Assert-Ok "Reaching the mock"
    docker @dc exec -T postgres wget -q -T 3 -O /dev/null http://1.1.1.1
    if ($LASTEXITCODE -eq 0) { throw "The test network can reach the internet; stopping." }
    @("Internet reachable from test network: no", "Stripe/Plaid names resolve to:") | Set-Content "$out\isolation.txt"
    docker @dc exec -T postgres getent hosts api.stripe.com sandbox.plaid.com production.plaid.com | Add-Content "$out\isolation.txt"

    $sampler = Start-Job { while ($true) { $t = Get-Date -Format s
        docker stats --no-stream --format "{{.Name}},{{.CPUPerc}},{{.MemUsage}}" | Where-Object { $_ -like "ledger-loadtest*" } | ForEach-Object { "$t,$_" }
        Start-Sleep 2 } }

    docker @dc run --rm -e "VUS=$Vus" -e "COPIES=$Copies" k6 | Tee-Object "$out\k6-output.txt"
    Assert-Ok "k6"

    docker @dc exec -T postgres wget -q -O - http://mock:8081/__mock/stats | Set-Content "$out\mock-stats.json"
    Get-Content loadtest\verify.sql -Raw | docker @dc exec -T postgres psql -U postgres -d payments | Tee-Object "$out\database.txt"
    Assert-Ok "Database checks"
}
finally {
    if ($sampler) { Stop-Job $sampler; Receive-Job $sampler | Set-Content "$out\container-usage.csv"; Remove-Job $sampler }
    docker @dc logs --no-color api | Select-String "ERR|panic" | Select-Object -First 200 | Out-File "$out\api-errors.txt"
    docker @dc down -v
}

if (-not $SkipIntegration) {
    # -v because the suite prints "ok" even when it skips everything.
    go test -tags=integration -count=1 -v ./internal/integration/... | Tee-Object "$out\integration-tests.txt"
}

# Windows PowerShell writes UTF-16; save plain UTF-8 and drop the app's JSON log
# lines and k6's progress display.
Get-ChildItem $out -Filter *.txt | Where-Object Length -gt 0 | ForEach-Object {
    $lines = Get-Content $_.FullName | Where-Object { $_ -notmatch '^\{"level"' -and $_ -notmatch '^(running \(|\S+\s+(\[|. \[|.{0,4}\[)|\s*$)' }
    [IO.File]::WriteAllLines($_.FullName, [string[]]@($lines))
}

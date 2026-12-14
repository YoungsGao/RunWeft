param([string]$Root = "$env:LOCALAPPDATA\RunWeft\service")
$ErrorActionPreference = 'Stop'
$base = 'http://127.0.0.1:18090/api/v2'
$ready = Invoke-RestMethod "$base/health/ready" -TimeoutSec 8
$task = Get-ScheduledTask -TaskName 'RunWeft Workstation'
$config = Get-Content -Raw -LiteralPath "$Root\connector.json" | ConvertFrom-Json
$credential = @{Authorization = "Connector $($config.connectorId):$($config.connectorToken)"}
$login = Invoke-RestMethod "$base/connector/auth" -Method Post -Headers $credential -TimeoutSec 8
$headers = @{Authorization = "Bearer $($login.accessToken)"}
$health = Invoke-RestMethod "$base/connector/health" -Headers $headers -TimeoutSec 10
$owner = Get-NetTCPConnection -State Listen -LocalAddress 127.0.0.1 -LocalPort 39121 -ErrorAction SilentlyContinue
$client = Get-NetTCPConnection -State Established -RemotePort 18090 -ErrorAction SilentlyContinue |
    Where-Object { (Get-Process -Id $_.OwningProcess -ErrorAction SilentlyContinue).ProcessName -eq 'Agents Anywhere' }
[pscustomobject]@{
    Supervisor = $task.State
    Server = $ready.status
    ConnectorOnline = $health.connectorOnline
    Platform = "$($health.readyRuntimes)/$($health.enabledRuntimes)"
    Codex = $health.codex
    OwnerListening = [bool]$owner
    DesktopConnected = [bool]$client
}
if ($task.State -ne 'Running' -or $ready.status -ne 'ready' -or !$health.connectorOnline -or
    $health.readyRuntimes -ne 5 -or $health.enabledRuntimes -ne 5 -or $health.codex -ne 'running' -or !$owner) {
    throw "Check RunWeft logs in $Root\logs"
}

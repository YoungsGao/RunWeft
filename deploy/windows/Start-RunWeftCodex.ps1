param([string]$Thread)
$ErrorActionPreference = 'Stop'
$cfg = Get-Content -Raw -LiteralPath "$PSScriptRoot\host.json" | ConvertFrom-Json
$endpoint = 'ws://127.0.0.1:39121'
$env:RUNWEFT_CODEX_TOKEN = (Get-Content -Raw -LiteralPath "$PSScriptRoot\secrets\codex").Trim()
try {
    $arguments = @('--remote', $endpoint, '--remote-auth-token-env', 'RUNWEFT_CODEX_TOKEN', '-C', $PWD.Path)
    if ($Thread) { $arguments += @('resume', ([Guid]::Parse($Thread)).ToString()) }
    & $cfg.codex @arguments
} finally {
    Remove-Item Env:\RUNWEFT_CODEX_TOKEN -ErrorAction SilentlyContinue
}

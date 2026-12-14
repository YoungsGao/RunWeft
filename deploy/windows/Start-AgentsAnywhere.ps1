$ErrorActionPreference = 'Stop'
$config = Get-Content -Raw -LiteralPath "$PSScriptRoot\host.json" | ConvertFrom-Json
$env:WORKBENCH_WEB_OUT_DIR = "$PSScriptRoot\desktop"
$env:WORKBENCH_API_ORIGIN = 'http://127.0.0.1:18090'
Start-Process -FilePath $config.desktop -WindowStyle Normal

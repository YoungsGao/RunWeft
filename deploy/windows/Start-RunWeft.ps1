#Requires -Version 5.1
[CmdletBinding()]
param([ValidateSet('Server', 'HTTPS')][string]$Component = 'Server')

$ErrorActionPreference = 'Stop'
$config = Import-PowerShellDataFile -LiteralPath (Join-Path $PSScriptRoot 'RunWeft.psd1')
$domain = ([string]$config.PublicHost).Trim()
if ($domain -and ($domain.Length -gt 253 -or $domain -notmatch '^(?:(?!-)[a-z0-9-]{1,63}(?<!-)\.)+[a-z][a-z0-9-]{0,62}(?<!-)$')) {
    throw 'PublicHost must be a DNS hostname without the scheme, port, or path.'
}
$port = $config.HttpPort
if ($port -isnot [int] -or $port -lt 1 -or $port -gt 65535) {
    throw 'HttpPort must be an integer from 1 to 65535.'
}

if ($Component -eq 'HTTPS') {
    if (!$domain) { throw 'Set PublicHost in RunWeft.psd1 before starting HTTPS.' }
    $env:RUNWEFT_PUBLIC_HOST = $domain
    $env:RUNWEFT_HTTP_PORT = [string]$port
    $env:RUNWEFT_CADDY_DATA = (Join-Path $PSScriptRoot 'data/caddy').Replace('\', '/')
    & (Join-Path $PSScriptRoot 'caddy.exe') run --config (Join-Path $PSScriptRoot 'Caddyfile') --adapter caddyfile
    exit $LASTEXITCODE
}

# These settings are supplied by this deployment's configuration and secret files.
foreach ($name in @('AA_SECRET', 'AA_SETUP_TOKEN', 'AA_DATABASE_DSN', 'AA_DATABASE_DSN_FILE', 'AA_MYSQL_PASSWORD')) {
    Remove-Item -LiteralPath "Env:$name" -ErrorAction SilentlyContinue
}

$env:AA_LISTEN = "127.0.0.1:$port"
$env:AA_PUBLIC_ORIGIN = if ($domain) { "https://$domain" } else { '' }
$env:AA_TRUSTED_PROXIES = '127.0.0.1/32'
$env:AA_REGISTRATION_OPEN = 'false'
$env:AA_WEB_DIR = Join-Path $PSScriptRoot 'web'
$env:AA_FILES_DIR = Join-Path $PSScriptRoot 'data/files'
$env:AA_MYSQL_ADDRESS = $config.MySqlAddress
$env:AA_MYSQL_DATABASE = $config.MySqlDatabase
$env:AA_MYSQL_USER = $config.MySqlUser
$env:AA_SECRET_FILE = Join-Path $PSScriptRoot 'secrets/aa_secret'
$env:AA_SETUP_TOKEN_FILE = Join-Path $PSScriptRoot 'secrets/setup_token'
$env:AA_MYSQL_PASSWORD_FILE = Join-Path $PSScriptRoot 'secrets/mysql_password'
$env:GIN_MODE = 'release'
& (Join-Path $PSScriptRoot 'agents-server.exe')
exit $LASTEXITCODE

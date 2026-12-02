#Requires -Version 5.1
[CmdletBinding()]
param(
    [Parameter(Mandatory, Position=0)][ValidateSet('Install', 'Pair', 'Start')][string]$Action,
    [Parameter(Position=1)][string]$Server,
    [string]$ConfigPath = (Join-Path $env:LOCALAPPDATA 'RunWeft/connector.json')
)

$ErrorActionPreference = 'Stop'
$project = Join-Path $PSScriptRoot 'connector'
$uv = Join-Path $PSScriptRoot 'bin/uv.exe'
if (!(Test-Path -LiteralPath $uv -PathType Leaf)) {
    $uv = (Get-Command uv -CommandType Application -ErrorAction Stop).Source
}
switch ($Action) {
    'Install' {
        # The release package supplies the uv lock and requires no global Python packages.
        & $uv sync --project $project --locked --no-dev --python 3.13
        exit $LASTEXITCODE
    }
    'Pair' {
        if (!$Server) { throw 'Usage: .\RunWeft-Connector.ps1 Pair https://your-domain' }
        if (Test-Path -LiteralPath $ConfigPath) {
            throw 'This config is already paired. Run Start, or use -ConfigPath to pair another file.'
        }
        & $uv run --project $project --no-sync anywhere-cli pair $Server --config $ConfigPath --no-start
        exit $LASTEXITCODE
    }
    'Start' {
        if (!(Test-Path -LiteralPath $ConfigPath -PathType Leaf)) { throw 'Pair the device first.' }
        & $uv run --project $project --no-sync anywhere-cli start --config $ConfigPath
        exit $LASTEXITCODE
    }
}

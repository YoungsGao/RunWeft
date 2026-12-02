#Requires -Version 5.1
[CmdletBinding()]
param([Security.SecureString]$MySqlPassword)

$ErrorActionPreference = 'Stop'
$secretsDir = Join-Path $PSScriptRoot 'secrets'
if (!(Test-Path -LiteralPath $secretsDir -PathType Container)) {
    $owner = [Security.Principal.WindowsIdentity]::GetCurrent().User
    $acl = New-Object Security.AccessControl.DirectorySecurity
    $acl.SetAccessRuleProtection($true, $false)
    foreach ($identity in @($owner, [Security.Principal.SecurityIdentifier]'S-1-5-32-544')) {
        $rule = [Security.AccessControl.FileSystemAccessRule]::new(
            $identity, 'FullControl', 'ContainerInherit,ObjectInherit', 'None', 'Allow'
        )
        $acl.AddAccessRule($rule)
    }
    New-Item -Path $secretsDir -ItemType Directory | Out-Null
    Set-Acl -LiteralPath $secretsDir -AclObject $acl
}

function Save-NewSecret([string]$name, [string]$value) {
    $path = Join-Path $secretsDir $name
    if (Test-Path -LiteralPath $path -PathType Leaf) { return }
    $bytes = [Text.Encoding]::UTF8.GetBytes($value)
    $stream = [IO.File]::Open($path, [IO.FileMode]::CreateNew, [IO.FileAccess]::Write)
    try { $stream.Write($bytes, 0, $bytes.Length) }
    finally {
        $stream.Dispose()
        [Array]::Clear($bytes, 0, $bytes.Length)
    }
}

$rng = [Security.Cryptography.RandomNumberGenerator]::Create()
$random = New-Object byte[] 32
try {
    foreach ($name in @('aa_secret', 'setup_token')) {
        $rng.GetBytes($random)
        Save-NewSecret $name ([BitConverter]::ToString($random).Replace('-', '').ToLowerInvariant())
    }
} finally {
    $rng.Dispose()
    [Array]::Clear($random, 0, $random.Length)
}

if (!(Test-Path -LiteralPath (Join-Path $secretsDir 'mysql_password') -PathType Leaf)) {
    if (!$MySqlPassword) { $MySqlPassword = Read-Host 'Password of the RunWeft MySQL user' -AsSecureString }
    $pointer = [Runtime.InteropServices.Marshal]::SecureStringToBSTR($MySqlPassword)
    try {
        $password = [Runtime.InteropServices.Marshal]::PtrToStringBSTR($pointer)
        if ([string]::IsNullOrEmpty($password) -or $password -match '[\x00\r\n]') {
            throw 'MySQL password must be non-empty and contained on one line.'
        }
        Save-NewSecret 'mysql_password' $password
    } finally {
        $password = $null
        [Runtime.InteropServices.Marshal]::ZeroFreeBSTR($pointer)
    }
}

$config = Join-Path $PSScriptRoot 'RunWeft.psd1'
if (!(Test-Path -LiteralPath $config)) {
    Copy-Item -LiteralPath (Join-Path $PSScriptRoot 'RunWeft.example.psd1') -Destination $config
}
Write-Output 'RunWeft configuration initialized. Edit RunWeft.psd1, then run Start-RunWeft.ps1.'

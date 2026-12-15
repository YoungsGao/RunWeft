#Requires -Version 7.0
# Shared desktop and Start menu entry for the managed Windows workstation.
$ErrorActionPreference = 'Stop'
$taskName = 'RunWeft Workstation'
$logFile = Join-Path $PSScriptRoot 'logs\desktop-start.log'
function Write-LaunchLog([string]$Line) {
    try { Add-Content -LiteralPath $logFile -Value "$(Get-Date -Format 'yyyy-MM-dd HH:mm:ss') $Line" -Encoding utf8 } catch {}
}
$gate = [System.Threading.Mutex]::new($false, 'Local\RunWeft.Workstation.DesktopLaunch')
$held = $false
$dialog = $null
$client = $null
try {
    try { $held = $gate.WaitOne(0) } catch [System.Threading.AbandonedMutexException] { $held = $true }
    if (-not $held) { return }
    $config = Get-Content -Raw -LiteralPath "$PSScriptRoot\host.json" | ConvertFrom-Json
    $env:WORKBENCH_WEB_OUT_DIR = "$PSScriptRoot\desktop"
    $env:WORKBENCH_API_ORIGIN = 'http://127.0.0.1:18091'
    if (!(Test-Path -LiteralPath $config.desktop -PathType Leaf)) { throw '找不到 Agents Anywhere 客户端。' }
    $scheduler = New-Object -ComObject Schedule.Service
    $scheduler.Connect()
    $task = $scheduler.GetFolder('\').GetTask($taskName)
    if (-not $task.Enabled) { throw 'Windows 计划任务 RunWeft Workstation 已被禁用。' }
    $started = $task.State -notin 2,4
    if ($started) { $null = $task.Run($null) }
    Write-LaunchLog "Requested desktop. Started background task=$started"
    $http = [Net.Http.HttpClientHandler]::new()
    $http.UseProxy = $false
    $http.AllowAutoRedirect = $false
    $client = [Net.Http.HttpClient]::new($http)
    $client.Timeout = [TimeSpan]::FromSeconds(4)
    $clock = [Diagnostics.Stopwatch]::StartNew()
    $ready = $false
    while ($clock.Elapsed.TotalSeconds -lt 90) {
        if (-not $dialog -and $clock.Elapsed.TotalSeconds -ge 1.5) {
            Add-Type -AssemblyName System.Windows.Forms
            [Windows.Forms.Application]::EnableVisualStyles()
            $dialog = [Windows.Forms.Form]::new()
            $dialog.Text = 'Agents Anywhere'
            $dialog.Icon = [Drawing.Icon]::ExtractAssociatedIcon($config.desktop)
            $dialog.StartPosition = 'CenterScreen'
            $dialog.FormBorderStyle = 'FixedDialog'
            $dialog.MinimizeBox = $true
            $dialog.MaximizeBox = $false
            $dialog.ClientSize = [Drawing.Size]::new(380,95)
            $label = [Windows.Forms.Label]::new()
            $label.Text = '正在启动工作站并连接服务器…'
            $label.SetBounds(20,20,340,24)
            $bar = [Windows.Forms.ProgressBar]::new()
            $bar.Style = 'Marquee'
            $bar.SetBounds(20,54,340,9)
            $dialog.Controls.AddRange(@($label,$bar))
            $dialog.Show()
        }
        if ($dialog) {
            [Windows.Forms.Application]::DoEvents()
            if ($dialog.IsDisposed) { return }
        }
        try {
            $request = $client.GetStringAsync("$env:WORKBENCH_API_ORIGIN/api/v2/health/ready")
            while (-not $request.IsCompleted) {
                if ($dialog) {
                    [Windows.Forms.Application]::DoEvents()
                    if ($dialog.IsDisposed) { return }
                }
                Start-Sleep -Milliseconds 100
            }
            $health = $request.GetAwaiter().GetResult() | ConvertFrom-Json
            $ready = $health.status -eq 'ready' -and $health.checks.database.status -eq 'ok'
        } catch { $ready = $false }
        if ($ready) { break }
        Start-Sleep -Milliseconds 350
    }
    if (-not $ready) { throw '暂时无法连接服务器。请检查网络后重新打开 Agents Anywhere。后台会继续尝试连接。' }
    if ($dialog) { $dialog.Close() }
    Start-Process -FilePath $config.desktop -WindowStyle Normal
    Write-LaunchLog "Server ready. Desktop launched in $([math]::Round($clock.Elapsed.TotalSeconds,1)) seconds."
} catch {
    Write-LaunchLog "Launch error: $($_.Exception.Message)"
    if ($dialog) { $dialog.Close() }
    Add-Type -AssemblyName System.Windows.Forms
    $null = [Windows.Forms.MessageBox]::Show($_.Exception.Message, 'Agents Anywhere', 'OK', 'Error')
    exit 1
} finally {
    if ($client) { $client.Dispose() }
    if ($dialog) { $dialog.Dispose() }
    if ($held) { $gate.ReleaseMutex() }
    $gate.Dispose()
}

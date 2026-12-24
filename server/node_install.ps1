# rcweb 节点安装脚本（Windows），由主机 __HUB__ 提供（server/node_install.ps1）。在要接进来的那台机器上，用平时登录的账号
# 开 PowerShell 跑：
#
#   & ([scriptblock]::Create((irm __HUB__/install.ps1))) -Name <名字> -Key <钥匙>     装上 / 升级 / 换钥匙
#   & ([scriptblock]::Create((irm __HUB__/install.ps1))) -Uninstall                   卸掉（Orca 里的东西不动）
#
# 名字和钥匙在网页「设置 → 机器 → 添加机器」里拿。可选：
#   -Root <目录>       项目都在哪个目录下（默认 ~\workspace、C:\workspace，都没有就是 ~）
#   -Projects a,b      固定列出来的项目（相对 -Root；不写也会从会话记录里自己发现）
#   -Port <端口>       本机回环上听哪个端口（claude 的 hooks 回调用；默认 7682）
#
# 对话开在 Orca 里（Windows 没有 tmux）。装成计划任务：登录后自启，不要管理员权限，桌面上不冒窗口。
# 以后主机上换了新版本，节点自己升级，不用再跑这个。
param(
    [string]$Name, [string]$Key, [string]$Root, [string]$Projects, [int]$Port,
    [string]$Hub = '__HUB__', [switch]$Uninstall
)
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

$Task = 'rcweb-node'
$Dir = Join-Path $env:LOCALAPPDATA 'rcweb-node'
$Exe = Join-Path $Dir 'rcweb-node.exe'
$Sup = Join-Path $Dir 'rcweb-supervisor.exe'
$Log = Join-Path $Dir 'rcweb-node.log'
$EnvF = Join-Path $HOME '.config\rcweb-node\env'

function Say($m) { Write-Host $m }

function Stop-Node {
    if (Get-ScheduledTask -TaskName $Task -ErrorAction SilentlyContinue) { Stop-ScheduledTask -TaskName $Task }
    # 看护进程没了节点跟着没；等它们真退了，文件才换得掉
    for ($i = 0; $i -lt 50; $i++) {
        $left = @(Get-Process -Name 'rcweb-node', 'rcweb-supervisor' -ErrorAction SilentlyContinue | Where-Object { $_.Path -eq $Exe -or $_.Path -eq $Sup })
        if ($left.Count -eq 0) { return }
        if ($i -eq 25) { $left | Stop-Process -Force -ErrorAction SilentlyContinue }
        Start-Sleep -Milliseconds 200
    }
    throw '原来的节点停不下来'
}

if ($Uninstall) {
    Stop-Node
    Unregister-ScheduledTask -TaskName $Task -Confirm:$false -ErrorAction SilentlyContinue
    Remove-Item -LiteralPath $Dir -Recurse -Force -ErrorAction SilentlyContinue
    Remove-Item -LiteralPath $EnvF -Force -ErrorAction SilentlyContinue
    Say '已卸掉。Orca 里的东西不受影响；主机上的登记在网页「设置 → 机器」里删。'
    return
}

if (-not $Name) { throw '要给 -Name（网页「设置 → 机器」里起的名字）' }
if (-not $Key) { throw '要给 -Key（添加机器时给的那一串）' }
if ($Name -notmatch '^[A-Za-z0-9][A-Za-z0-9_-]*$') { throw "名字只能是字母、数字、- 和 _: $Name" }
if ($env:PROCESSOR_ARCHITECTURE -ne 'AMD64') { throw "不支持的 CPU: $env:PROCESSOR_ARCHITECTURE" }
if (-not (Test-Path (Join-Path $env:APPDATA 'orca'))) { Say '提醒: 没找到 Orca，装上并打开以后才能在这台上开对话' }
if (-not (Get-Command git -ErrorAction SilentlyContinue)) { Say '提醒: 没找到 git，看改动、克隆项目要用它' }

# 签名（见 node_auth.go）：HMAC-SHA256(钥匙, "<用途>|<名字>|<时间>|<随机数>")，钥匙本身不上网
$File = 'windows-amd64'
$Ts = [DateTimeOffset]::UtcNow.ToUnixTimeSeconds()
$rnd = New-Object byte[] 16
$rng = [Security.Cryptography.RandomNumberGenerator]::Create(); $rng.GetBytes($rnd); $rng.Dispose()
$Nonce = -join ($rnd | ForEach-Object { $_.ToString('x2') })
$h = New-Object Security.Cryptography.HMACSHA256
$h.Key = [Text.Encoding]::UTF8.GetBytes($Key)
$Mac = -join ($h.ComputeHash([Text.Encoding]::UTF8.GetBytes("download:$File|$Name|$Ts|$Nonce")) | ForEach-Object { $_.ToString('x2') })

New-Item -ItemType Directory -Force -Path $Dir, (Split-Path $EnvF) | Out-Null
$New = Join-Path $Dir 'rcweb-node.new.exe'
Say "从 $Hub 下载 $File 的 rcweb"
$wc = New-Object Net.WebClient
$wc.Headers['Authorization'] = "Rcweb-Node v=1,name=$Name,ts=$Ts,n=$Nonce,mac=$Mac"
try { $wc.DownloadFile("$Hub/node/download/$File", $New) }
catch {
    $msg = $_.Exception.Message
    $resp = $_.Exception.InnerException.Response
    if ($resp) { $msg = (New-Object IO.StreamReader($resp.GetResponseStream(), [Text.Encoding]::UTF8)).ReadToEnd() }
    throw "没下载下来: $msg"
}
$Want = $wc.ResponseHeaders['X-Rcweb-Sha256']
$Got = (Get-FileHash -Algorithm SHA256 -LiteralPath $New).Hash.ToLower()
if (-not $Want -or $Want -ne $Got) { Remove-Item $New; throw "校验和对不上（$Got ≠ $Want），没装" }
$Build = (& $New version | Out-String).Trim()
if ($LASTEXITCODE -ne 0 -or -not $Build) { throw '下载的程序在这台机器上跑不起来' }
Say "版本 $Build"

# ---- 环境文件：留着原来的，只改这几项 ----
$conf = [ordered]@{}
if (Test-Path -LiteralPath $EnvF) {
    foreach ($l in [IO.File]::ReadAllLines($EnvF)) { if ($l -match '^([A-Za-z_][A-Za-z0-9_]*)=(.*)$') { $conf[$Matches[1]] = $Matches[2] } }
}
$conf['RCWEB_HUB'] = $Hub
$conf['RCWEB_NAME'] = $Name
$conf['RCWEB_NODE_KEY'] = $Key
$conf['RCWEB_SUPERVISED'] = '1'
if ($Port) { $conf['RCWEB_LISTEN'] = "127.0.0.1:$Port" } elseif (-not $conf['RCWEB_LISTEN']) { $conf['RCWEB_LISTEN'] = '127.0.0.1:7682' }
if ($Root) { $conf['RCWEB_ROOT'] = (Resolve-Path -LiteralPath $Root).Path.TrimEnd('\') }
elseif (-not $conf['RCWEB_ROOT']) {
    $conf['RCWEB_ROOT'] = @((Join-Path $HOME 'workspace'), 'C:\workspace', $HOME) | Where-Object { Test-Path -LiteralPath $_ } | Select-Object -First 1
}
if ($Projects) { $conf['RCWEB_PROJECTS'] = $Projects }
if (-not $conf['RCWEB_TERM_SKIP_PERMISSIONS']) { $conf['RCWEB_TERM_SKIP_PERMISSIONS'] = '0' }

# ---- 换上去 ----
Stop-Node
if (Test-Path -LiteralPath $Exe) { Move-Item -Force -LiteralPath $Exe -Destination "$Exe.prev" }
Move-Item -LiteralPath $New -Destination $Exe
& $Exe install-supervisor $Sup
if ($LASTEXITCODE -ne 0) { throw '看护进程没装上' }
[IO.File]::WriteAllLines($EnvF, [string[]]($conf.GetEnumerator() | ForEach-Object { "$($_.Key)=$($_.Value)" }), (New-Object Text.UTF8Encoding $false))
# 里面有钥匙：只留自己、系统和管理员
$me = [Security.Principal.WindowsIdentity]::GetCurrent().User.Value
& icacls $EnvF /inheritance:r /grant "*${me}:F" '*S-1-5-18:F' '*S-1-5-32-544:F' | Out-Null
Remove-Item -LiteralPath (Join-Path $HOME '.local\state\rcweb\upgrade-skip') -Force -ErrorAction SilentlyContinue

# 计划任务带不了环境变量：看护进程从同目录的这个文件知道配置在哪
[IO.File]::WriteAllText((Join-Path $Dir 'env-path'), $EnvF, (New-Object Text.UTF8Encoding $false))
$user = [Security.Principal.WindowsIdentity]::GetCurrent().Name
$action = New-ScheduledTaskAction -Execute $Sup -Argument "supervise `"$Exe`" `"$Log`"" -WorkingDirectory $HOME
$trigger = New-ScheduledTaskTrigger -AtLogOn -User $user
$principal = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Limited
$settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -StartWhenAvailable `
    -ExecutionTimeLimit ([TimeSpan]::Zero) -MultipleInstances IgnoreNew -RestartCount 10 -RestartInterval (New-TimeSpan -Minutes 1)
Register-ScheduledTask -TaskName $Task -Action $action -Trigger $trigger -Principal $principal -Settings $settings -Force `
    -Description "rcweb 节点 $Name（连到 $Hub）" | Out-Null

function Read-NewLog($from) {
    if (-not (Test-Path -LiteralPath $Log)) { return '' }
    $fs = [IO.File]::Open($Log, 'Open', 'Read', 'ReadWrite,Delete')
    try {
        if ($from -le $fs.Length) { [void]$fs.Seek($from, 'Begin') }
        (New-Object IO.StreamReader($fs, [Text.Encoding]::UTF8)).ReadToEnd()
    } finally { $fs.Dispose() }
}
$start = 0
if (Test-Path -LiteralPath $Log) { $start = (Get-Item -LiteralPath $Log).Length }
Start-ScheduledTask -TaskName $Task
for ($i = 0; $i -lt 30; $i++) {
    if ((Read-NewLog $start) -match '已连上主机') { Say "已连上 $Hub，这台在页面上叫 $Name。"; return }
    Start-Sleep 1
}
Say '装好了，但 30 秒内没看到连上主机。这次启动以来的日志：'
Say (((Read-NewLog $start) -split "`n" | Select-Object -Last 20) -join "`n")
throw '没连上主机'

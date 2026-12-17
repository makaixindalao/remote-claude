# sync.ps1 — 把当前目录这个项目同步到 VPS（Windows PowerShell 5.1+ / PowerShell 7）。命令由 VPS 上的 remote-claude 打印：
#
#   & ([scriptblock]::Create((irm …/sync.ps1))) ssh://用户@地址:端口/项目根目录 [-Name 名字] [-Stop] [-Yes]
#
#   -Name  在 VPS 上叫什么（默认当前目录名）   -Stop  停止同步，两边文件都保留   -Yes  不确认
#
# 和 sync.sh 做同样的事。传给 ssh 的远端命令里不要用双引号：PowerShell 5.1 会把它们弄丢。
param(
    [Parameter(Position = 0)][string]$Target = '',
    [string]$Name = '',
    [switch]$Stop,
    [switch]$Yes
)

function Invoke-RemoteClaudeSync {
    param([string]$Target, [string]$Name, [bool]$Stop, [bool]$Yes)
    # 用 Continue 再逐个看退出码：Stop 模式下 5.1 会把 ssh 写到 stderr 的普通提示当成异常
    $ErrorActionPreference = 'Continue'
    $ProgressPreference = 'SilentlyContinue'
    $mv = '0.18.1'
    $raw = if ($env:RC_RAW_URL) { $env:RC_RAW_URL } else { 'https://raw.githubusercontent.com/makaixindalao/remote-claude/main' }
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

    if ($Target -notmatch '^ssh://([A-Za-z0-9._-]+)@(\[[0-9A-Fa-f:]+\]|[A-Za-z0-9.-]+):([0-9]+)(/[A-Za-z0-9._/-]+)$') {
        throw '命令不完整，请在 VPS 上运行 remote-claude sync-command 重新复制'
    }
    $port = $Matches[3]
    $root = $Matches[4].TrimEnd('/')
    $dest = $Matches[1] + '@' + $Matches[2].Trim('[', ']')

    $here = (Get-Location -PSProvider FileSystem).ProviderPath
    $homeDir = [IO.Path]::GetFullPath($HOME)
    $sep = [IO.Path]::DirectorySeparatorChar
    if (($homeDir.TrimEnd($sep) + $sep).StartsWith($here.TrimEnd($sep) + $sep, [StringComparison]::OrdinalIgnoreCase) -or
        $here -eq [IO.Path]::GetPathRoot($here)) {
        throw "当前在 $here，这不是项目目录。先 cd 到要同步的项目里"
    }
    if (-not $Name) { $Name = Split-Path -Leaf $here }
    if ($Name -notmatch '^[A-Za-z0-9_][A-Za-z0-9._-]*$') { throw "目录名「$Name」里有空格或特殊字符，用 -Name 起个英文名字" }
    $rdir = "$root/$Name"
    Write-Host "`n  $here  ->  ${dest}:$rdir`n"

    # ---- Mutagen ----
    $mutagen = (Get-Command mutagen -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1).Source
    if (-not $mutagen) {
        $dir = Join-Path $env:LOCALAPPDATA "Programs\mutagen\$mv"
        $mutagen = Join-Path $dir 'mutagen.exe'
        if (-not (Test-Path $mutagen)) {
            if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64' -or $env:PROCESSOR_ARCHITEW6432 -eq 'ARM64') {
                $arch = 'arm64'; $want = 'd0dd95b60f6077f0c02baee3128f754c1507bc4abfa63ae0bcae12e01a3d45f1'
            } else {
                $arch = 'amd64'; $want = '76f8223d5e6b607efdd9516473669ae5492e4f142887352d59bc6934d1f07a2d'
            }
            Write-Host '  下载同步工具 Mutagen…'
            $zip = Join-Path ([IO.Path]::GetTempPath()) "mutagen-$mv-$PID.zip"
            try {
                Invoke-WebRequest -UseBasicParsing -ErrorAction Stop -OutFile $zip "https://github.com/mutagen-io/mutagen/releases/download/v$mv/mutagen_windows_${arch}_v$mv.zip"
                if ((Get-FileHash -Algorithm SHA256 $zip).Hash -ne $want) { throw 'Mutagen 校验和不对' }
                Expand-Archive -Force -ErrorAction Stop $zip $dir
            } finally { Remove-Item -Force -ErrorAction SilentlyContinue $zip }
        }
        # 以后新开的终端里也能直接敲 mutagen
        $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
        if (($userPath -split ';') -notcontains $dir) {
            [Environment]::SetEnvironmentVariable('Path', ((@($userPath, $dir) | Where-Object { $_ }) -join ';'), 'User')
        }
        $env:Path = "$env:Path;$dir"
    }
    & $mutagen version | Out-Null
    if ($LASTEXITCODE -ne 0) { throw 'Mutagen 跑不起来' }
    Write-Host '  [ok] Mutagen'

    # ---- 会话名：同一个目录 + 同一个远端总是算出同一个名字，再次执行就认得出来 ----
    $sha = [Security.Cryptography.SHA256]::Create()
    $hash = [BitConverter]::ToString($sha.ComputeHash([Text.Encoding]::UTF8.GetBytes("$here|${dest}:$port$rdir"))).Replace('-', '').Substring(0, 8).ToLower()
    $session = 'rc-' + ($Name -replace '[^A-Za-z0-9]', '-') + '-' + $hash
    & $mutagen sync list $session 2>&1 | Out-Null
    $exists = ($LASTEXITCODE -eq 0)

    if ($Stop) {
        if (-not $exists) { Write-Host '  这个目录没有在同步'; return }
        & $mutagen sync terminate $session
        if ($LASTEXITCODE -ne 0) { throw '停止失败' }
        Write-Host '  [ok] 已停止，两边的文件都保留着'
        return
    }

    # ---- SSH ----
    if (-not (Get-Command ssh -ErrorAction SilentlyContinue)) {
        throw '没有 ssh。在 Windows「设置 > 系统 > 可选功能」里添加「OpenSSH 客户端」，然后新开一个 PowerShell 重试'
    }
    $batch = @('-n', '-o', 'BatchMode=yes', '-o', 'ConnectTimeout=15', '-p', $port, $dest)
    $err = (& ssh -o StrictHostKeyChecking=accept-new @batch true 2>&1 | Out-String)
    if ($LASTEXITCODE -ne 0) {
        if ($err -match 'IDENTIFICATION HAS CHANGED') { throw 'VPS 的主机指纹和以前不一样。如果是重装过系统，用 ssh-keygen -R 删掉旧指纹后重试' }
        if ($err -notmatch 'ermission denied|Too many authentication failures') { throw "连不上 $dest（端口 $port）：$($err.Trim())" }
        $sshDir = Join-Path $HOME '.ssh'
        $key = @('id_ed25519', 'id_ecdsa', 'id_rsa') | ForEach-Object { Join-Path $sshDir $_ } | Where-Object { Test-Path "$_.pub" } | Select-Object -First 1
        if (-not $key) {
            $key = Join-Path $sshDir 'id_ed25519'
            if (Test-Path $key) { throw "$key 没有对应的 .pub 公钥文件，先用 ssh-keygen -y 补上" }
            New-Item -ItemType Directory -Force $sshDir | Out-Null
            # 空口令的写法 5.1 和 7 不一样：5.1 会吞掉空字符串参数，要写成带引号的
            if ($PSVersionTable.PSVersion.Major -ge 7) { & ssh-keygen -q -t ed25519 -N '' -f $key }
            else { & ssh-keygen -q -t ed25519 -N '""' -f $key }
            if ($LASTEXITCODE -ne 0) { throw '生成 SSH 密钥失败' }
        }
        Write-Host '  第一次连接，请输入 VPS 的登录密码（只用这一次）'
        Get-Content -Raw "$key.pub" | & ssh -o PubkeyAuthentication=no -o PreferredAuthentications=keyboard-interactive,password -p $port $dest "umask 077; mkdir -p ~/.ssh; { echo; tr -d '\r'; } >> ~/.ssh/authorized_keys"
        if ($LASTEXITCODE -ne 0) { throw "没登录上。VPS 如果只允许密钥登录，把 $key.pub 的内容加到 VPS 的 ~/.ssh/authorized_keys，再执行一次" }
        & ssh @batch true 2>&1 | Out-Null
        if ($LASTEXITCODE -ne 0) { throw 'VPS 不接受密钥登录。在 VPS 上运行 remote-claude install，按提示打开，然后再执行一次' }
    }
    Write-Host '  [ok] SSH'

    # ---- 同步 ----
    if ($exists) {
        & $mutagen sync resume $session 2>&1 | Out-Null
        & $mutagen sync flush $session | Out-Null
        if ($LASTEXITCODE -ne 0) { throw "同步出错，看详情：mutagen sync list -l $session" }
        Write-Host '  [ok] 这个项目已经在同步了'
        return
    }
    $there = (& ssh @batch "ls -A '$rdir' 2>/dev/null | head -n 1" | Out-String).Trim()
    if ($there -and -not $Yes) {
        Write-Host "  VPS 上已经有 $rdir，里面有文件。"
        Write-Host '  两边会合并：只有一边有的文件会补到另一边，两边都有但内容不同的会保留成冲突等你处理。'
        if ((Read-Host '  确定是同一个项目，继续？[y/N]') -notmatch '^(y|yes)$') { throw '已取消。想用别的名字可以加 -Name' }
    }
    if ($env:RC_IGNORE_FILE) { $rules = Get-Content -Raw -Encoding UTF8 $env:RC_IGNORE_FILE }
    else {
        $rules = (Invoke-WebRequest -UseBasicParsing -ErrorAction Stop "$raw/config/ignores/common.ignore").Content
        if ($rules -is [byte[]]) { $rules = [Text.Encoding]::UTF8.GetString($rules) }
    }
    $flags = @($rules -split "`r?`n" | Where-Object { $_ -and $_ -notmatch '^#' } | ForEach-Object { "--ignore=$_" })
    & ssh @batch "mkdir -p '$root' ~/.local/state/rcweb"
    if ($LASTEXITCODE -ne 0) { throw '在 VPS 上建目录失败' }
    & $mutagen sync create --name $session --label managed-by=remote-claude-sync @flags $here "${dest}:${port}:$rdir"
    if ($LASTEXITCODE -ne 0) { throw '建立同步失败（原因见上面）' }
    Write-Host '  第一次同步，文件多的话要等一会儿…'
    & $mutagen sync flush $session | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "同步出错，看详情：mutagen sync list -l $session" }
    & ssh @batch "f=~/.local/state/rcweb/synced-projects; grep -qxF '$Name' `$f 2>/dev/null || echo '$Name' >> `$f"
    & $mutagen daemon register 2>&1 | Out-Null
    Write-Host '  [ok] 同步好了，以后两边的改动会自动同步'
    Write-Host "`n  看状态：mutagen sync list`n  停止：  在这个目录里再执行一次刚才的命令，末尾加上 -Stop`n"
}

# 不用 exit：这段是在你当前的 PowerShell 窗口里跑的，exit 会把窗口一起关掉
try { Invoke-RemoteClaudeSync -Target $Target -Name $Name -Stop $Stop.IsPresent -Yes $Yes.IsPresent }
catch { Write-Host "`n同步没有建立：$($_.Exception.Message)" -ForegroundColor Red }

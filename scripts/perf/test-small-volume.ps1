param(
    [switch]$Elevated,
    [ValidatePattern('^[0-9a-f]{32}$')][string]$RunId = ([Guid]::NewGuid().ToString('N'))
)
$ErrorActionPreference = 'Stop'
$hopsendP41Root = [IO.Path]::GetFullPath((Join-Path $PSScriptRoot '../..'))
$hopsendP41Executable = Join-Path $hopsendP41Root 'dist/tests/hopsend-integration.test.exe'
if (-not (Test-Path -LiteralPath $hopsendP41Executable -PathType Leaf)) {
    throw '先构建验收程序：go test -c -o dist/tests/hopsend-integration.test.exe ./tests/integration'
}
$hopsendP41Work = Join-Path $hopsendP41Root 'work'
$hopsendP41Output = [IO.Path]::GetFullPath((Join-Path $hopsendP41Work ('p41-small-volume-' + $RunId)))
if (-not $hopsendP41Output.StartsWith($hopsendP41Work + '\', [StringComparison]::OrdinalIgnoreCase)) { throw '输出目录越界' }
$hopsendP41Identity = [Security.Principal.WindowsIdentity]::GetCurrent()
$hopsendP41Admin = ([Security.Principal.WindowsPrincipal]::new($hopsendP41Identity)).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
if (-not $hopsendP41Admin) {
    if ($Elevated) { throw '未获得管理员授权，未创建虚拟卷' }
    if ($PSCommandPath.Contains('"')) { throw '脚本路径无效' }
    Write-Host '将申请管理员授权，仅创建新的 128 MiB 专用 VHD；测试后卸载虚拟卷并保留证据。'
    $hopsendP41Process = Start-Process -FilePath 'powershell.exe' -Verb RunAs -WindowStyle Hidden -ArgumentList ('-NoProfile -ExecutionPolicy Bypass -File "' + $PSCommandPath + '" -Elevated -RunId ' + $RunId) -Wait -PassThru
    if ($hopsendP41Process.ExitCode -ne 0) {
        $hopsendP41Failure = Join-Path $hopsendP41Output 'failure.json'
        if (Test-Path -LiteralPath $hopsendP41Failure) { Write-Host ([IO.File]::ReadAllText($hopsendP41Failure)) }
        throw ('专用卷验收未通过，退出码：' + $hopsendP41Process.ExitCode + '；完整记录：' + $hopsendP41Output)
    }
    Write-Host ('验收记录：' + $hopsendP41Output)
    exit 0
}
$hopsendP41Run = $RunId
if (Test-Path -LiteralPath $hopsendP41Output) { throw '拒绝复用已有目录' }
New-Item -ItemType Directory -Path $hopsendP41Output | Out-Null
$hopsendP41Image = Join-Path $hopsendP41Output 'dedicated-128MiB.vhd'
if ($hopsendP41Image.Contains('"') -or $hopsendP41Image.Contains("`r") -or $hopsendP41Image.Contains("`n")) { throw '虚拟盘路径无效' }
$hopsendP41Plan = Join-Path $hopsendP41Output 'create-vhd.txt'
$hopsendP41Commands = @(
    ('create vdisk file="' + $hopsendP41Image + '" maximum=128 type=expandable')
    ('select vdisk file="' + $hopsendP41Image + '"')
    'attach vdisk'
    'exit'
)
# DiskPart consumes the active ANSI code page. Reject unrepresentable paths
# instead of silently passing another path to a privileged native utility.
$hopsendP41NativeEncoding = [Text.Encoding]::GetEncoding([Globalization.CultureInfo]::CurrentCulture.TextInfo.ANSICodePage)
$hopsendP41CommandText = ($hopsendP41Commands -join "`r`n") + "`r`n"
if ($hopsendP41NativeEncoding.GetString($hopsendP41NativeEncoding.GetBytes($hopsendP41CommandText)) -cne $hopsendP41CommandText) { throw '虚拟盘路径不能无损转换为 DiskPart 的系统编码' }
[IO.File]::WriteAllText($hopsendP41Plan, $hopsendP41CommandText, $hopsendP41NativeEncoding)
$hopsendP41Attached = $false
$hopsendP41OldVolume = $env:HOPSEND_P41_VOLUME
$hopsendP41OldReport = $env:HOPSEND_P41_DISK_REPORT
try {
    Start-Transcript -Path (Join-Path $hopsendP41Output 'transcript.log') -ErrorAction Stop | Out-Null
    Get-Command Get-DiskImage, Get-Disk, New-Partition, Format-Volume, Dismount-DiskImage -ErrorAction Stop | Out-Null
    # Capture both streams without NativeCommandError terminating before stderr
    # and the native exit code have been recorded.
    $hopsendP41NativeInfo = [Diagnostics.ProcessStartInfo]::new()
    $hopsendP41NativeInfo.FileName = Join-Path $env:SystemRoot 'System32/diskpart.exe'
    $hopsendP41NativeInfo.Arguments = '/s "' + $hopsendP41Plan + '"'
    $hopsendP41NativeInfo.UseShellExecute = $false
    $hopsendP41NativeInfo.CreateNoWindow = $true
    $hopsendP41NativeInfo.RedirectStandardOutput = $true
    $hopsendP41NativeInfo.RedirectStandardError = $true
    $hopsendP41NativeInfo.StandardOutputEncoding = $hopsendP41NativeEncoding
    $hopsendP41NativeInfo.StandardErrorEncoding = $hopsendP41NativeEncoding
    $hopsendP41Native = [Diagnostics.Process]::new()
    $hopsendP41Native.StartInfo = $hopsendP41NativeInfo
    try {
        if (-not $hopsendP41Native.Start()) { throw '无法启动 DiskPart' }
        $hopsendP41Stdout = $hopsendP41Native.StandardOutput.ReadToEndAsync()
        $hopsendP41Stderr = $hopsendP41Native.StandardError.ReadToEndAsync()
        if (-not $hopsendP41Native.WaitForExit(60000)) {
            $hopsendP41Native.Kill()
            $hopsendP41Native.WaitForExit()
            throw 'DiskPart 在一分钟内未结束，已停止本次专用卷创建'
        }
        [IO.File]::WriteAllText((Join-Path $hopsendP41Output 'diskpart.stdout.log'), $hopsendP41Stdout.Result, [Text.UTF8Encoding]::new($false))
        [IO.File]::WriteAllText((Join-Path $hopsendP41Output 'diskpart.stderr.log'), $hopsendP41Stderr.Result, [Text.UTF8Encoding]::new($false))
        if ($hopsendP41Native.ExitCode -ne 0) { throw ('创建虚拟盘失败，DiskPart退出码：' + $hopsendP41Native.ExitCode + '；检查stdout/stderr日志') }
    } finally { $hopsendP41Native.Dispose() }
    $hopsendP41DiskImage = Get-DiskImage -ImagePath $hopsendP41Image
    $hopsendP41Attached = [bool]$hopsendP41DiskImage.Attached
    if (-not $hopsendP41Attached) { throw '新虚拟盘未挂载' }
    $hopsendP41Disk = $hopsendP41DiskImage | Get-Disk
    # Formatting is only permitted on the disk returned by our exact new VHD.
    if ($hopsendP41Disk.IsBoot -or $hopsendP41Disk.IsSystem -or $hopsendP41Disk.PartitionStyle -ne 'RAW' -or $hopsendP41Disk.Size -gt 256MB -or $hopsendP41Disk.Size -lt 64MB) { throw '拒绝初始化非新建的专用小虚拟盘' }
    $hopsendP41Disk | Initialize-Disk -PartitionStyle MBR -PassThru | Out-Null
    $hopsendP41Partition = New-Partition -DiskNumber $hopsendP41Disk.Number -UseMaximumSize -AssignDriveLetter
    if ($hopsendP41Partition.DiskNumber -ne $hopsendP41Disk.Number -or -not $hopsendP41Partition.DriveLetter) { throw '新分区身份不符' }
    $hopsendP41Volume = $hopsendP41Partition | Format-Volume -FileSystem NTFS -NewFileSystemLabel 'HOPSEND-P41' -Confirm:$false
    if ($hopsendP41Volume.FileSystemLabel -ne 'HOPSEND-P41' -or $hopsendP41Volume.DriveLetter -eq $env:SystemDrive.TrimEnd(':')) { throw '卷身份检查失败' }
    $hopsendP41Drive = [string]$hopsendP41Volume.DriveLetter + ':\'
    $hopsendP41TestRoot = Join-Path $hopsendP41Drive 'HopSend-validation'
    New-Item -ItemType Directory -Path $hopsendP41TestRoot | Out-Null
    @{volume_guid=$hopsendP41Volume.Path; run_id=$hopsendP41Run} | ConvertTo-Json | Set-Content -LiteralPath (Join-Path $hopsendP41TestRoot 'volume-sentinel.json') -Encoding ASCII
    $hopsendP41BinaryHash = (Get-FileHash -LiteralPath $hopsendP41Executable -Algorithm SHA256).Hash.ToLowerInvariant()
    @{run_id=$hopsendP41Run; image=$hopsendP41Image; disk_number=$hopsendP41Disk.Number; volume_guid=$hopsendP41Volume.Path; size=$hopsendP41Volume.Size; test_binary_sha256=$hopsendP41BinaryHash; test='actual ENOSPC with production engine, authenticated HTTPS receiver and SQLite; synthetic byte fixtures; no SFTP throughput claim'} | ConvertTo-Json | Set-Content -LiteralPath (Join-Path $hopsendP41Output 'volume-identity.private.json') -Encoding UTF8
    $env:HOPSEND_P41_VOLUME = $hopsendP41TestRoot
    $env:HOPSEND_P41_DISK_REPORT = Join-Path $hopsendP41Output 'diskfull-report.json'
    [Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)
    & $hopsendP41Executable '-test.v' '-test.timeout=120s' '-test.run=^TestDedicatedSmallVolumeDiskFullRecovery$' *> (Join-Path $hopsendP41Output 'test.log')
    if ($LASTEXITCODE -ne 0) { throw ('磁盘满或恢复检查未通过：' + $hopsendP41Output) }
    $hopsendP41Report = Get-Content -LiteralPath $env:HOPSEND_P41_DISK_REPORT -Raw | ConvertFrom-Json
    if (-not $hopsendP41Report.complete -or $hopsendP41Report.results.Count -ne 7) { throw '测试未形成完整真实验收证据' }
    $hopsendP41Expected = @('write','sqlite','publishing','renamed','download-folder','upload-finalize-journal','upload-folder') | Sort-Object
    $hopsendP41Actual = @($hopsendP41Report.results | ForEach-Object { $_.scenario }) | Sort-Object
    if (@(Compare-Object $hopsendP41Expected $hopsendP41Actual).Count -ne 0) { throw '缺少指定测试场景或包含重复结果' }
    foreach ($hopsendP41Result in $hopsendP41Report.results) {
        if (-not $hopsendP41Result.recovered -or $hopsendP41Result.fill_windows_error -notin @(39,112) -or $hopsendP41Result.final_sha256 -notmatch '^[0-9a-f]{64}$') { throw '恢复、原生磁盘满错误或最终哈希证据不完整' }
    }
    if ((Get-FileHash -LiteralPath $hopsendP41Executable -Algorithm SHA256).Hash.ToLowerInvariant() -ne $hopsendP41BinaryHash) { throw '验收程序在本次测试中变化' }
    Write-Host ('验收通过，证据保存在：' + $hopsendP41Output)
} catch {
    @{at=[DateTime]::UtcNow.ToString('o');message=$_.Exception.Message;detail=($_ | Out-String);script_stack=$_.ScriptStackTrace;complete=$false} | ConvertTo-Json -Depth 4 | Set-Content -LiteralPath (Join-Path $hopsendP41Output 'failure.json') -Encoding UTF8
    throw
} finally {
    $env:HOPSEND_P41_VOLUME = $hopsendP41OldVolume
    $env:HOPSEND_P41_DISK_REPORT = $hopsendP41OldReport
    # Query only this exact new image. Never detach another disk or delete files.
    if ((Test-Path -LiteralPath $hopsendP41Image) -and (Get-DiskImage -ImagePath $hopsendP41Image -ErrorAction SilentlyContinue).Attached) {
        Dismount-DiskImage -ImagePath $hopsendP41Image -ErrorAction Stop
    }
    Write-Host ('专用 VHD 已保留供复核：' + $hopsendP41Output)
    try { Stop-Transcript -ErrorAction Stop | Out-Null } catch { }
}

# Windows 专用小卷磁盘满验收

这是 P4.1 的磁盘边界子项，独立验证既有下载与上传的安全发布和恢复；不依赖 P3 未合并的多源实现，也不关闭 P2.8 干净系统、物理多源或 DERP 性能门槛。

## 当前入口

Windows NTFS 主机上，在测试分支构建并运行：

```powershell
New-Item -ItemType Directory -Force dist/tests | Out-Null
go test -c -o dist/tests/hopsend-integration.test.exe ./tests/integration
powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/perf/test-small-volume.ps1
```

[脚本](../../scripts/perf/test-small-volume.ps1) 申请 Windows 管理员授权。它只创建新的 128 MiB 动态 VHD，反查该精确镜像关联的磁盘，只允许初始化 RAW、非系统、非启动且不超过256MiB的磁盘。新分区设为 `HOPSEND-P41` NTFS，测试代码再次核验卷 GUID、大小、标签和固定的 `HopSend-validation` 根，拒绝系统卷和复用运行目录。

镜像、日志和报告保存在 `work/p41-small-volume-<随机ID>`，结束或失败后卸载这个精确镜像，不删除证据。不要将旧报告目录传入新测试。正常 CI 未设置专用卷时明确 Skip；普通权限下仍测试系统卷误指向会被拒绝，以及生成文件的稀疏范围只释放未确认尾部的实际物理分配。

## 七个场景

| 场景 | 故障与恢复检查 |
|---|---|
| `write` | 第0块确认后，仅对生成暂存的未确认尾部建立原生NTFS稀疏洞，再真实填满卷。后续WriteAt/Sync失败不能被确认或发布；删除filler后重开SQLite，核验并复用实际成功同步提交的块，完成全文件SHA-256 |
| `sqlite` | 目标数据和任务库分卷。第0块Sync后填满任务库卷，观察真实SQLITE_FULL。已有WAL页中的成功事务仍有效，失败事务不得成为确认；重开并重取未确认块 |
| `publishing` | 所有块已确认后填满目标卷，观察发布操作。操作可能仍成功；若正式文件出现必须完整，重开仍能正确对账 |
| `renamed` | 正式文件重命名之后填满卷，观察完成事务与重开行为，保留完整正式文件 |
| `download-folder` | 已确认目录包后填满目标卷，删除预先关闭的1MiB预留文件，允许创建不完整展开。失败不得出现正式目录；恢复复用全部目录包块，重建展开并核验中文路径、空目录和文件哈希 |
| `upload-finalize-journal` | 受认证HTTPS创建会话并确认全部块后，执行WAL检查点截断，再填满接收任务库卷。真实finalize事务失败不发布；重启接收Agent，保留会话与已确认块，再完成全文件校验与发布 |
| `upload-folder` | 接收目录包已确认后填满共享卷，再释放1MiB用于部分展开。真实HTTPS finalize失败不能发布半成品；重启接收Agent，重新核验并重建展开，完成目录内容校验 |

测试使用合成数据；内存源/直接写入已授权暂存的夹具只负责字节送达。实际落盘、Sync、SQLite、HTTPS授权和确认、finalize、目录展开和同卷发布都走生产实现。它不代替跨设备SFTP、磁盘控制器断电或所有文件系统验收。

## 报告与判定

`diskfull-report.json` 包含各场景的真实原生满盘错误、传输是否失败、恢复前确认数、复用数、发布可见性、接收端重启状态和最终哈希。夹具填满卷必须获得 Windows 39或112；传输异常可能被目录/HTTPS包装，因此 `transfer_disk_full_classified=false` 仅表示不能展开为原生错误，不能解释成“没有填满卷”。

脚本核对七个场景集合、每项恢复标记/哈希和验收EXE前后SHA-256；测试也保留失败场景记录。完整原生日志、镜像身份、EXE哈希与 transcript 仅留本机，公开结果不包含账号、Token、私钥或真实用户文件。

NTFS可能保留开放句柄对应的分配，不能用Truncate假定下一块必定失败。缓存写入和WAL中已预分配的空间也可能让若干后续操作成功；断言跟随真实Sync与事务边界，不伪造固定失败块数。删除filler后有界等待专用卷可用空间回读，避免一个用例尚未释放空间时污染下一个。发布附近如果仍成功，必须保留这项真实结果。

实际证据、首轮失败和修正见 [P4.1磁盘子项验收](../validation/P4.1-disk-full.md)。完整P4.1仍需独立来源的单/多源吞吐、直连/DERP/混合网络矩阵及对应前提。

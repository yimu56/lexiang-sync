# 乐享同步 lexiang-sync

本地目录 → 腾讯乐享知识库的实时同步工具。监控一个或多个本地目录，发现新文件或文件内容变化后，自动上传到各自映射的乐享知识库位置；文件被修改时以新版本形式更新，不产生重复条目。

## 功能特性

- **多目录映射**：在 `jobs` 中配置任意多组"本地目录 → 知识库位置"映射，各目录独立监控、独立上传、独立记录
- **实时监控**：按可配置间隔（默认 1 秒）轮询目录，文件写入稳定（连续两轮大小与修改时间无变化）后才上传，避免拿到半成品
- **增量同步**：新文件上传为知识库新条目；已有文件被修改时，自动读取原条目 file_id 上传为新版本
- **防重复**：上传记录持久化，记录 entry_id、大小、修改时间，重启后不会重传；上传成功但记录尚未落盘就崩溃时，启动后按云端同名条目对账并复用原条目走版本更新
- **上传校验**：直传时统计实际发出的字节数并与声明长度比对，存储端返回 MD5 形式的 ETag 时再比对内容哈希；上传前后复核文件大小与修改时间，文件在上传过程中被改写则整单作废重试
- **内容校验（可选）**：开启 `md5_check` 后，上传前先比对文件内容 MD5，内容未变化的文件（如删除后原样重建）自动跳过，避免冗余版本
- **安全过滤**：自动跳过 `~$`、`.tmp`、`.part` 等临时与半成品文件
- **失败重试**：单文件最多重试 3 次，失败后等文件变化再触发，不影响其他文件
- **大文件上传**：直传请求不设总超时，按实际进展判断，只有连续 120 秒没有任何字节发出才中止；上行带宽低或文件体积大都不会被固定超时误杀
- **启动自检**：运行前逐任务校验目标知识库可达性，失败时做有限次退避重试；仍然失败则只暂停该任务并由后台定期重试，其它任务照常运行
- **后台常驻**：默认以原生窗口运行，关闭窗口时可选择退出或最小化到后台；最小化后从任务栏通知区域的图标恢复，托盘菜单还提供打开日志与退出；同一配置文件只允许一个实例，避免重复上传

## 工作原理

通过乐享 MCP 网关（streamable-http）调用乐享服务，上传遵循标准三步流程：

```
file_apply_upload        申请预签名上传凭证（session_id + upload_url）
HTTP PUT                 文件内容直传腾讯云 COS
file_commit_upload       提交会话，正式创建知识库条目
```

更新已有文件时，先通过 `entry_describe_entry` 取得 file_id，再以版本更新方式重新上传。

## 编译

仅依赖 Go 标准库，无 CGO，任何装有 Go 1.21+ 的环境可直接编译。

**一键构建（Windows）**：双击 `build.bat`，或命令行执行 `build.bat`，产物输出到 `dist\`：

```
dist\lexiang-sync.exe         目录同步主程序
dist\lexiang-config-gen.exe   配置生成器
```

**手动构建**：

```bash
CGO_ENABLED=0 go build -trimpath -ldflags "-H windowsgui -s -w" -o lexiang-sync.exe .
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o lexiang-config-gen.exe ./configgen
```

注意：`go run .` 或不带 `-H windowsgui` 的 `go build` 会生成控制台子系统程序，运行时仍会出现黑色控制台窗口；需要无黑窗的发行版请用 `build.bat` 或上述带 `-H windowsgui` 的命令。

## 配置

首次运行会在程序同目录生成 `config.json` 模板，填写后重新运行即可。多目录映射示例：

```json
{
  "mcp_url": "https://mcp.lexiang-app.com/mcp",
  "token": "（乐享 MCP 访问令牌，lxmcp_ 开头）",
  "poll_interval_sec": 1,
  "md5_check": false,
  "state_file": "uploaded.json",
  "log_file": "sync.log",
  "jobs": [
    {
      "name": "唐诗",
      "watch_dir": "C:\\docs\\唐诗",
      "parent_entry_id": "（唐诗知识库根节点 entry_id）",
      "sync_existing": false
    },
    {
      "name": "宋词",
      "watch_dir": "C:\\docs\\宋词",
      "parent_entry_id": "（宋词知识库根节点 entry_id）",
      "sync_existing": false
    }
  ]
}
```

| 字段 | 说明 |
|------|------|
| `token` | 乐享 MCP 网关访问令牌，明文保存在本文件，注意不要提交到仓库或外传 |
| `jobs[].name` | 任务名，用于日志前缀与状态文件命名；缺省取目录名 |
| `jobs[].watch_dir` | 被监控的本地目录，仅处理该层文件，不含子目录 |
| `jobs[].parent_entry_id` | 该目录对应的知识库根节点 ID，可从知识库一级目录接口获取；不同目录可指向不同知识库，也可指向同一知识库的不同位置 |
| `jobs[].sync_existing` | `true` 表示启动时把该目录已有文件全部上传；`false` 表示只处理启动后新出现或有变化的文件 |
| `poll_interval_sec` | 扫描间隔（秒），默认 1，所有任务共用 |
| `transfer_threads` | 每个任务的并发上传线程数，默认 3，范围 1-32（越界自动钳制）。多线程适合大量小文件；单条上行带宽有限时调大并不会更快 |
| `md5_check` | `true` 表示开启内容校验：触发上传前先比对 MD5，与上次上传记录一致则跳过（校验结果会随上传记录存档）。默认关闭 |
| `state_file` / `log_file` | 上传记录与运行日志文件路径（相对程序目录） |

**传输顺序**：待传文件进入优先队列，始终按**文件体积从小到大**出队，多个线程各自取队首。因此一批文件里小文件会先落地，大文件排在后面；大文件正在上传时不可抢占。

**兼容旧版单目录格式**：只配一个目录时，也可不写 `jobs`，直接用顶层 `watch_dir` + `parent_entry_id` + `sync_existing` 字段，两种格式可随时互换。

**状态文件拆分规则**：配置多个任务时，各任务的上传记录自动拆分为 `uploaded_<任务名>.json`；只有一个任务时沿用 `state_file` 原名。从单任务扩展为多任务时，把原有 `uploaded.json` 改名为对应任务的记录文件（如 `uploaded_唐诗.json`），即可保留历史记录、避免重复上传。

## 配置生成器（可选）

随仓库附带一个本地 Web 版配置生成器，省去手写 `config.json`：

- **自动拉取云端知识库**：填入访问令牌后，自动加载全部团队下的全部知识库（含分页）
- **一键获取凭据**：点「获取凭据」在新标签打开 `https://lexiangla.com/ai/claw`，登录后复制 `lxmcp_` 令牌，回到页面点「粘贴填入」即可自动识别并填入（读取剪贴板需浏览器授权）
- **左侧路径 / 右侧知识库**：每行一组映射，左侧输入本地目录，右侧下拉选择云端知识库
- **云端子文件夹可选**：知识库选中后可继续选择其中的任意层文件夹，同步目标即该文件夹；不选则落到知识库根节点。配置里保存的是目标节点的 `parent_entry_id`，编辑旧配置时会自动还原出「知识库 / 文件夹」路径
- **目录可直接选**：本地路径既可粘贴，也可点「选择目录」在弹窗里逐级浏览磁盘与文件夹。浏览器出于安全限制拿不到绝对路径，因此由本地服务读取目录列表（`GET /api/dirs`），选中后自动回填
- **表单反馈**：映射行内校验必填项、重复本地目录与重复云端位置，实时提示未保存状态；知识库按团队分组，保存后可查看并复制生成的配置
- **界面适配**：桌面端双栏布局，移动端自动切换单栏，并跟随系统深浅色模式
- **B/S 架构**：本地起一个 HTTP 服务，浏览器操作，保存即写入 `config.json`（原文件自动备份为 `.bak`）

```bash
CGO_ENABLED=0 go build -ldflags "-s -w" -o lexiang-config-gen.exe ./configgen
lexiang-config-gen.exe                 # 默认 http://127.0.0.1:8765，自动打开浏览器
lexiang-config-gen.exe -config ..\lexiang-sync\config.json   # 指定读写的配置文件
```

| 参数 | 说明 |
|------|------|
| `-addr` | 监听地址，默认 `127.0.0.1:8765` |
| `-config` | 读写的 config.json 路径，默认当前目录，用于预填与保存 |
| `-no-open` | 启动后不自动打开浏览器 |

## 运行

```bash
lexiang-sync.exe
lexiang-sync.exe -config D:\path\to\config.json
lexiang-sync.exe -console          # 调试模式：额外打开控制台查看实时日志
```

默认以原生窗口运行，窗口内显示配置文件、日志文件与任务数，并提供「打开日志」「最小化到后台」「退出程序」三个按钮。点击窗口关闭按钮会询问：

- **是**：退出同步程序
- **否**：最小化到后台继续同步，从任务栏通知区域双击图标恢复窗口

最小化后托盘菜单提供「显示主窗口」「最小化到后台」「打开日志」「退出程序」。同一个 `config.json` 只允许一个进程运行，重复启动会提示并从托盘恢复已有窗口。

日志始终写入 `log_file`；需要实时控制台输出时使用 `-console`。日志带任务名前缀，示例：

```
2026-12-08 14:31:20  [唐诗] 监控已启动: C:\docs\唐诗 → 知识库根节点 {parent_entry_id}
2026-12-08 14:31:20  [宋词] 监控已启动: C:\docs\宋词 → 知识库根节点 {parent_entry_id}
2026-12-08 14:31:28  [唐诗] ✅ 报告.docx（新建，382104 字节）已上传 → https://lexiangla.com/pages/{entry_id}
2026-12-08 14:31:35  [宋词] ⏭️ 笔记.txt 内容哈希一致（8824c761），跳过上传
```

## 注意事项

- token 属于敏感凭证，`config.json` 已列入 `.gitignore`，请勿提交到公开仓库
- 默认无控制台窗口，运行日志写入 `log_file`；需要实时查看时用 `-console` 启动
- 目标知识库的写入权限由 token 对应账号决定；无权限或 `parent_entry_id` 无效时启动自检失败，该任务被暂停并每 30 秒重试一次，其余任务不受影响
- 上传内容不做转换，本地文件以附件形式进入知识库
- 目录监控为轮询模式，适合文档类同步场景；超大文件建议适当调大 `poll_interval_sec`

## 目录结构

```
lexiang-sync/
├── lexiang-sync.go        同步主程序源码
├── tray_windows.go        Windows 主窗口与托盘
├── go.mod                 Go module 定义
├── build.bat              一键构建脚本（输出 dist/）
├── config.example.json    配置示例
├── configgen/
│   ├── main.go            配置生成器（本地 Web 服务）
│   └── page.html          生成器页面
├── .gitignore
├── LICENSE                MIT
└── README.md
```

## License

[MIT](LICENSE) © yimu56

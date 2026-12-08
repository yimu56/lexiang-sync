# 乐享同步 lexiang-sync

本地目录 → 腾讯乐享知识库的实时同步工具。监控指定目录，发现新文件或文件内容变化后，自动上传到乐享知识库对应位置；文件被修改时以新版本形式更新，不产生重复条目。

## 功能特性

- **实时监控**：按可配置间隔（默认 1 秒）轮询目录，文件写入稳定（连续两轮大小与修改时间无变化）后才上传，避免拿到半成品
- **增量同步**：新文件上传为知识库新条目；已有文件被修改时，自动读取原条目 file_id 上传为新版本
- **防重复**：`uploaded.json` 记录已上传文件的 entry_id、大小、修改时间，重启后不会重传
- **内容校验（可选）**：开启 `md5_check` 后，上传前先比对文件内容 MD5，内容未变化的文件（如删除后原样重建）自动跳过，避免冗余版本
- **安全过滤**：自动跳过 `~$`、`.tmp`、`.part` 等临时与半成品文件
- **失败重试**：单文件最多重试 3 次，失败后等文件变化再触发，不影响其他文件
- **启动自检**：运行前校验 token 与目标知识库可达性，配置错误立即报错退出

## 工作原理

通过乐享 MCP 网关（streamable-http）调用乐享服务，上传遵循标准三步流程：

```
file_apply_upload        申请预签名上传凭证（session_id + upload_url）
HTTP PUT                 文件内容直传腾讯云 COS
file_commit_upload       提交会话，正式创建知识库条目
```

更新已有文件时，先通过 `entry_describe_entry` 取得 file_id，再以版本更新方式重新上传。

## 编译

仅依赖 Go 标准库，无 CGO，任何装有 Go 1.21+ 的环境可直接编译：

```bash
CGO_ENABLED=0 go build -ldflags "-s -w" -o lexiang-sync.exe lexiang-sync.go
```

## 配置

首次运行会在程序同目录生成 `config.json` 模板，填写后重新运行即可：

```json
{
  "mcp_url": "https://mcp.lexiang-app.com/mcp",
  "token": "（乐享 MCP 访问令牌，lxmcp_ 开头）",
  "watch_dir": "（监控目录绝对路径，例如 D:\\docs）",
  "parent_entry_id": "（目标知识库根节点 entry_id）",
  "poll_interval_sec": 1,
  "sync_existing": false,
  "md5_check": false,
  "state_file": "uploaded.json",
  "log_file": "sync.log"
}
```

| 字段 | 说明 |
|------|------|
| `token` | 乐享 MCP 网关访问令牌，明文保存在本文件，注意不要提交到仓库或外传 |
| `watch_dir` | 被监控的本地目录，仅处理该层文件，不含子目录 |
| `parent_entry_id` | 目标知识库根节点 ID，即知识库 URL `https://lexiangla.com/spaces/{space_id}` 对应根节点，可从知识库一级目录接口获取 |
| `poll_interval_sec` | 扫描间隔（秒），默认 1 |
| `sync_existing` | `true` 表示启动时把目录中已有文件全部上传；`false` 表示只处理启动后新出现或有变化的文件 |
| `md5_check` | `true` 表示开启内容校验：触发上传前先比对 MD5，与上次上传记录一致则跳过（校验结果会随上传记录存档）。默认关闭 |
| `state_file` / `log_file` | 上传记录与运行日志文件路径（相对程序目录） |

## 运行

```bash
lexiang-sync.exe
lexiang-sync.exe -config D:\path\to\config.json
```

运行后控制台与日志文件同步输出，示例：

```
2026-12-08 13:54:28  ✅ 报告.docx（新建，382104 字节）已上传 → https://lexiangla.com/pages/{entry_id}
2026-12-08 13:55:02  ✅ 报告.docx（更新版本，390112 字节）已上传 → https://lexiangla.com/pages/{entry_id}
```

## 注意事项

- token 属于敏感凭证，`config.json` 已列入 `.gitignore`，请勿提交到公开仓库
- 目标知识库的写入权限由 token 对应账号决定，无权限时会在启动自检阶段报错
- 上传内容不做转换，本地文件以附件形式进入知识库
- 目录监控为轮询模式，适合文档类同步场景；超大文件建议适当调大 `poll_interval_sec`

## 目录结构

```
lexiang-sync/
├── lexiang-sync.go        源码（单文件）
├── go.mod                 Go module 定义
├── config.example.json    配置示例
├── .gitignore
├── LICENSE                MIT
└── README.md
```

## License

[MIT](LICENSE) © yimu56

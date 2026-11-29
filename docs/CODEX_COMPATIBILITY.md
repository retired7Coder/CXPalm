# Codex 版本兼容

Windows 桌面的旧 IPC 在部分新版中不再启动。适配器作为官方支持的
`CODEX_CLI_PATH` 覆盖命令，透明转发桌面与其原生后端之间的 JSONL 通信。
网关通过仅当前 Windows 用户可访问的命名管道订阅这个后端。
远程控制的会话必须已经由官方桌面加载。

| 检测结果 | 使用方式 |
| --- | --- |
| 桌面早于 26.1117，原 IPC 可用 | 保留原 IPC 协议 11、13 |
| 桌面 26.1117 及以后，CLI 0.171.x | 使用原后端代理，验证实时会话和请求版本 |
| 其他 CLI 协议 | 保留官方桌面透传，提示更新 CXPalm 适配器 |

已在 Windows Codex 26.1120.6357.0、CLI 0.171.0-alpha.13.2 上通过真实后端
读取、流式回复、只读工具执行、同轮引导和停止测试。审批测试覆盖原请求绑定、
重复决定、原生解决通知和权限范围校验。
停止测试覆盖原生后端与适配器通道，网页确认框之后的完整停止流程尚待复测。

已读同步使用原后端的 `thread/readState/update`，绑定看到的原生 revision，
并等待原生回执更新。旧版继续采用原有的已读广播和桌面身份上下文。

分页回包标记 `summary` 或 `notLoaded` 时，保留已通过实时事件收到的消息内容，
避免回复结束后因空概要字段覆盖内容。

桌面包与 CLI 独立版本化。代理从启动它的官方桌面进程定位 MSIX 资源，按桌面
版本缓存官方后端及配套可执行文件，保留官方文件内容。桌面升级后重新定位对应
资源。CXPalm 的自定义 IPC 地址保持原有连接行为。默认地址先探测原 IPC，再
探测适配器。新版适配器也尝试提供空闲的标准 IPC 地址，以兼容已有网关。

发送和设置请求复用桌面原后端，保留现有模型与权限。引导、停止绑定原轮次。
审批只有收到原后端的 `serverRequest/resolved` 后才确认，超时结果保留为未确认。
后台订阅和恢复只发送读取请求。未知消息继续透传，无法验证的状态撤下控制权限。
公开思考摘要用于远程展示。

使用 Go 1.27.3 或更新的 1.27 工具链构建两个程序。

```powershell
go test ./...
go build -trimpath -o artifacts/cxpalm-codex-compat.exe ./cmd/cxpalm
go build -trimpath -o artifacts/cxpalm-codex.exe ./cmd/cxpalm-codex
./deploy/install-codex-compat.ps1 -ArtifactsDirectory ./artifacts
```

安装脚本备份原网关及用户级 `CODEX_CLI_PATH`，安装代理并重启 CXPalm。
退出并重新打开 Codex 后，新启动的桌面后端经过代理。安装过程保留 Codex 版本。
运行 `cxpalm.exe doctor --config <配置路径> --follow` 可以核对实际桌面版本、
后端协议和原生会话快照。正在使用的账号、配置及设备授权由现有 CXPalm 数据库管理。

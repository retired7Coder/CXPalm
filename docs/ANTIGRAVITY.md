# Antigravity 合规接入说明（ACP）

CXPalm 通过 Antigravity CLI 官方公开的 **Agent Client Protocol (`agy acp`)** 接入 Antigravity，作为独立多引擎 Provider（`antigravity`）与现有官方 Codex 桌面通道（`codex`）并存。

## 合规与所有权边界

1. **绝不接管桌面主聊天**：Codex 主聊天仍完全归官方 Codex 桌面执行；CXPalm 管理的 Antigravity 会话使用独立命名空间（`agv:*`）和显式执行所有权，不逆向、不注入、不读取 Antigravity App/IDE 私有状态或登录凭据。
2. **认证完全由官方 CLI 处理**：用户须先在本机终端运行 `agy` 或 `agy acp --login` 完成官方登录。未登录时网关返回明确引导提示，绝不代存或读取任何 Google 账号 Token。
3. **协议版本 Fail-Closed**：启动 `agy acp` 时先完成 ACP `initialize` 握手并校验 `protocolVersion == 1`，不兼容版本直接断开并拒绝写入；不向代理开放未授权的客户端文件系统/终端覆写回调。
4. **工作区与文件 Rooted**：Antigravity 会话仅允许在显式白名单目录（`antigravityWorkspaces`、已知本地项目目录或 CXPalm 独立无项目工作区）中启动；附件上传与回复引用的文件/图片下载均受工作区根目录与 20 MiB 上限约束。
5. **按次审批与不可重放**：ACP `session/request_permission` 仅向远程客户端暴露本次有效选项（`accept` / `decline` / `cancel`），不透出永久 `allow_always` 全局放行；进程断开或超时后变更回执保持 `unknown`，绝不自动重发。

## 可选配置项

在 CXPalm 配置文件（JSON）中可按需添加：

```json
{
  "antigravityEnabled": true,
  "antigravityBin": "C:/path/to/agy.exe",
  "antigravityWorkspaces": [
    "D:/workspace/my-project"
  ],
  "antigravitySandbox": true
}
```

- `antigravityEnabled`：可选布尔开关；省略时自动检测本机 `agy`。
- `antigravityBin`：可选绝对路径；省略时从本机 `PATH` 查找 `agy`。
- `antigravityWorkspaces`：可选绝对路径白名单列表，会显示在新建会话的项目选项中。
- `antigravitySandbox`：设为 `true` 时向 `agy acp` 附加 `--sandbox` 参数启用终端沙箱。

## 当前支持能力

- 新建会话（选择 `Antigravity` 引擎与允许的工作区）、重命名、归档/取消归档
- 流式对话、公开思考摘要折叠、工具调用与文件 Diff 折叠（支持按需 `chat.item` 懒加载）
- 同轮引导（绑定 `expectedTurn` 防错轮）、停止取消（`session/cancel`）
- 交互式权限审批（`acp/session/request_permission`）
- 动态模型/思考强度切换（`session/set_config_option`）与本地 Skill 元数据目录
- 会话快照与历史本地持久化（SQLite `antigravity_sessions`）、分页历史与“我的问题”导航
- 附件上传（图片/资源块）与回复中工作区文件/图片的 rooted 下载
- 任务完成与待审批通知提醒

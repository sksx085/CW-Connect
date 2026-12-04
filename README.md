# CW-Connect

**C**odex × **W**eChat

在个人微信里管理 Codex 桌面会话。CW-Connect 基于 **cc-connect v1.5.4**，保留上游的个人微信登录和 Codex App Server 接入，在此基础上扩展会话管理、实时状态和多台主机的路由。感谢 cc-connect 作者和贡献者。 [上游仓库](https://github.com/chenhg5/cc-connect) · [上游基线 v1.5.4](https://github.com/chenhg5/cc-connect/tree/v1.5.4)

## 新增功能

| 功能 | 微信里怎么用 |
| --- | --- |
| 切换已有 Codex 聊天 | 发 `/switch_chat`，按主机、工作区、最近聊天或归档聊天查找。也可用 `/switch_chat <标题关键词>` 在当前主机搜索。 |
| 查看当前聊天 | 发 `/now`，查看当前选中的 Codex 聊天、主机和工作区。 |
| 续聊与历史同步 | 切入时读取最新文字历史。新消息写回原来的 Codex 会话和工作环境。`/history more` 可继续翻看历史。 |
| 按聊天设置模型和推理档位 | 发 `/switch_model` 或 `/switch_reasoning`，从对应主机的模型和支持档位中选择。更改在后续轮次生效。 |
| 看实时状态 | 切入聊天时显示处理中、等待确认、完成等状态和排队条数。`/status` 可随时查看。 |
| 普通消息排队 | 当前轮进行中时，普通消息进入 Codex 的原生队列，按顺序处理。 |
| 上传图片和文件 | 在微信直接发送图片或文件。图片作为图像输入交给 Codex，文件保存到当前聊天所在主机的工作区。 |
| 给当前轮补充内容 | 发 `插入：补充内容`，把文字交给正在进行的轮次。 |
| 收进展和完成提示 | 有新的过程信息时，约每 30 秒合并公开进展与已记录的动作。每轮结束显示结果和完成、失败或中止的状态。 |
| 收集故障日志 | 发 `/bug_collect`，助手回传诊断 ZIP，包含版本、当前会话连接类型、近期故障事件和可识别的错误码。 |
| 多台主机和可选 HTTPS 网关 | 在同一个微信私聊中切换本机和已配置的远程 Codex 主机。网关单独构建和启用，也可使用直接 SSH。 |

实时会话通过对应机器的 Codex daemon 读取状态和操作原会话。微信收到的是整理后的进展和正式回复。 [Codex App Server](https://learn.chatgpt.com/docs/app-server)

桌面和微信接入同一个 App Server 时，可以读取实时状态、使用「插入：」补充当前轮，并切换模型和推理档位。如果桌面启动了独立的 App Server，普通消息仍会进入原会话的 Codex 队列，沿用桌面的当前设置。正在运行的桌面轮次结束后可以接着处理队列。桌面已经空闲时，可在桌面打开该会话并启动队列。

## 安装与绑定微信

从 [GitHub Releases](https://github.com/sksx085/CW-Connect/releases) 下载 macOS Apple Silicon 的主程序。其他平台可用 Go 1.25 或更新版本构建。

~~~sh
git clone https://github.com/sksx085/CW-Connect.git
cd CW-Connect
go build -tags no_web -trimpath -o cw-connect ./cmd/cc-connect
~~~

1. 在对应主机登录 Codex。启用实时会话时，使用支持原生队列的 Codex App Server daemon。已有桌面会话可以复用正在运行的 daemon。
2. 复制配置模板，将 `work_dir` 改成要使用的本地工作区绝对路径。
3. 扫码绑定个人微信，并确认 `allow_from` 只包含自己的微信账户。启动后在机器人私聊发送 `/switch_chat`。

~~~sh
cp docs/cw-connect.example.toml ./cw-connect.toml
./cw-connect weixin setup --config ./cw-connect.toml --project cw-connect --set-allow-from-empty
./cw-connect --config ./cw-connect.toml
~~~

`shared_chat_workflow` 启用会话菜单和历史接续。`shared_chat_live` 启用状态、原生队列、同轮插入和进展提醒。已有聊天沿用它在 Codex 中的运行配置。经机器人新建的聊天采用机器人设定的权限。 [配置模板](docs/cw-connect.example.toml)

`/bug_collect` 可由绑定的微信账号使用。ZIP 里的 `report.json` 记录运行环境和最近一次异常，`events.jsonl` 收录近两小时内最近的诊断事件。导出的字段限于事件、时间、状态和已知错误码。微信文件发送失败时，助手会把诊断包保存到本机数据目录的 `diagnostics` 文件夹，并回复文件路径。

## 多台主机和可选网关

给每台远程主机配置可无交互登录的 SSH 别名，查验 SSH 主机公钥，并确认该主机的 Codex 已登录。

~~~toml
[projects.agent.options.shared_chat_hosts.mac-mini]
label = "Mac mini"
ssh = "my-mac-mini"
codex_cmd = "/opt/homebrew/bin/codex"
~~~

图片和文件通过相同的 SSH 连接传到选中的远程工作区。微信与另一客户端都连到同一个 Codex App Server 时，可以插入正在运行的轮次。默认连接 Codex CLI 管理的后台服务。若会话由使用自定义 Unix socket 的 App Server 运行，可以在本机选项或对应主机表中设置 `shared_chat_socket`，填写该主机上的绝对路径。

可选的 `cw-connect-gateway` 通过 TLS 和 Bearer 令牌转发到配置内的 SSH 目标。使用网关时，在主机的 `ssh_config` 中配置 `ProxyCommand`。网关和机器人可同机运行并通过回环地址连接，手机仍在微信私聊中使用。 [部署网关](docs/cw-connect-gateway.md)

## 继承与许可证

CW-Connect 是 cc-connect 的扩展。保留上游 Go 模块路径、配置结构和服务兼容性，供从 cc-connect 迁移时使用显式配置路径。CW-Connect 的版本检查和更新指向本仓库的 GitHub Releases。

上游在其 README 中声明 MIT License。CW-Connect 沿用 MIT 并保留上游署名。 [上游许可声明](https://github.com/chenhg5/cc-connect/blob/v1.5.4/README.md#-license) · [许可证](LICENSE)

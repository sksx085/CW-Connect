# CW-Connect

**C**odex × **W**eChat

在个人微信里管理 Codex 桌面会话。CW-Connect 基于 **cc-connect v1.5.4**，保留上游的个人微信登录和 Codex App Server 接入，在此基础上扩展会话管理、实时状态和多台主机的路由。感谢 cc-connect 作者和贡献者。 [上游仓库](https://github.com/chenhg5/cc-connect) · [上游基线 v1.5.4](https://github.com/chenhg5/cc-connect/tree/v1.5.4)

## 新增功能

| 功能 | 微信里怎么用 |
| --- | --- |
| 切换已有 Codex 聊天 | 发 `/switch_chat`，按主机、工作区、最近聊天或归档聊天查找。也可用 `/switch_chat <标题关键词>` 在当前主机搜索。 |
| 命令拼写提示 | 发 `/swicth_chat` 会收到 `/switch_chat` 的建议。发 `/help` 查看命令。 |
| Codex 常用命令 | 发 `/codex` 查看常用入口。`/resume` 打开选聊菜单，`/rename 新标题` 更新原聊天标题，`/compact` 压缩空闲聊天的上下文。 |
| Codex 目标 | 发 `@goal 目标内容` 给当前聊天设目标，发 `@goal` 查看。用 `@goal edit 新目标`、`@goal pause`、`@goal resume`、`@goal clear` 管理。`/goal` 也可用。 |
| 查看当前聊天 | 发 `/now`，查看当前选中的 Codex 聊天、主机和工作区。 |
| 续聊与历史查看 | 切入聊天时不自动刷出旧记录，新消息直接写回原来的 Codex 会话和工作环境；需要时发 `/history`（及 `/history more`）按需查看历史。 |
| 按聊天设置模型和推理档位 | 发 `/switch_model` 或 `/switch_reasoning`，从对应主机的模型和支持档位中选择。更改在后续轮次生效。 |
| 按聊天设置权限 | 发 `/permissions workspace` 允许 Codex 读写工作区，或发 `/permissions read-only` 切换到只读。设置保存到当前聊天，后续轮次沿用。 |
| 看实时状态 | 切入聊天时显示处理中、等待确认、完成等状态和排队条数。`/status` 可随时查看。 |
| 普通消息排队 | 当前轮进行中时，普通消息进入 Codex 的原生队列，按顺序处理。 |
| 上传图片和文件 | 单独发图时，助手提示填写说明。发来文字后，之前的图片与说明一起提交。文件保存到当前聊天所在主机的工作区。 |
| 给当前轮补充内容 | 发 `插入：补充内容`，把文字和等待说明的图片交给正在进行的轮次。 |
| 收进展和完成提示 | 处理中默认约每 180 秒汇总工具调用和公开进展（单轮最多 2 次，避免刷屏触发微信限流）。正式回复底部附上此轮的模型、推理档位、用量和工作目录。 |
| 调整提醒间隔 | 发 `/progress` 查看设置，发 `/progress 60` 改为每分钟一次，或发 `/progress off` 关闭过程提醒。完成通知继续发送。 |
| 收集故障日志 | 发 `/bug_collect`，助手回传诊断 ZIP，包含版本、当前会话连接类型、近期故障事件和可识别的错误码。 |
| 多台主机和可选 HTTPS 网关 | 在同一个微信私聊中切换本机和已配置的远程 Codex 主机。网关单独构建和启用，也可使用直接 SSH。 |

实时会话通过对应机器的 Codex daemon 读取状态和操作原会话。微信收到的是整理后的进展和正式回复。 [Codex App Server](https://learn.chatgpt.com/docs/app-server)

桌面和微信接入同一个 App Server 时，可以读取实时状态、使用「插入：」补充当前轮，并切换模型、推理档位和权限。如果桌面启动了独立的 App Server，使用默认权限的聊天仍可通过原会话的 Codex 队列接收普通消息。为聊天指定权限后，助手需要接手该聊天才能按已选权限提交消息。

## 安装与绑定微信

### 交给 Codex 安装或更新

把下面这段发给要部署的电脑上的 Codex Agent。

~~~text
请在这台电脑上安装或更新 CW-Connect，把个人微信接到本机 Codex。

每次执行都从 https://github.com/sksx085/CW-Connect/releases/latest 读取当前最新的正式发布。选择适配本机系统和架构的 cw-connect 主程序，并按同一发布的 SHA256SUMS 校验。需要源码构建时，使用这次发布返回的 Git 标签和对应的配置模板。

已有 CW-Connect 时，比较已安装版本与最新发布。需要更新时，备份程序，复用原配置、微信绑定、数据目录和后台服务，更新后重启服务。已是最新时直接验证服务。

首次安装时，按发布说明配置用户级后台服务。需要登录 Codex 或绑定微信时，请提示我完成登录或扫码，并检查 allow_from 只包含绑定的微信账号。

请围绕安装、更新和验证推进，自行处理可恢复的问题。完成后确认助手正在运行、微信轮询已就绪，并告诉我安装结果。
~~~

### 手动安装

从 [最新正式发布](https://github.com/sksx085/CW-Connect/releases/latest) 下载与系统和架构匹配的主程序。源码构建需要 Go 1.25 或更新版本。使用 GitHub CLI 查询最新发布的标签后，可以从对应源码构建。

~~~sh
cw_release_tag=$(gh api repos/sksx085/CW-Connect/releases/latest --jq .tag_name) &&
git clone --depth 1 --branch "$cw_release_tag" https://github.com/sksx085/CW-Connect.git &&
cd CW-Connect &&
go build -tags no_web -trimpath -ldflags "-X main.version=$cw_release_tag" -o cw-connect ./cmd/cc-connect
~~~

1. 在对应主机登录 Codex。启用实时会话时，使用支持原生队列的 Codex App Server daemon。已有桌面会话可以复用正在运行的 daemon。
2. 复制配置模板，将 `work_dir` 改成要使用的本地工作区绝对路径。
3. 扫码绑定个人微信，并确认 `allow_from` 只包含自己的微信账户。启动后在机器人私聊发送 `/switch_chat`。

~~~sh
cp docs/cw-connect.example.toml ./cw-connect.toml
./cw-connect weixin setup --config ./cw-connect.toml --project cw-connect --set-allow-from-empty
./cw-connect --config ./cw-connect.toml
~~~

`shared_chat_workflow` 启用会话菜单和历史接续。`shared_chat_live` 启用状态、原生队列、同轮插入和进展提醒。发 `/permissions` 可查看权限设置。两个权限选项都会在所选沙盒范围内自动执行，无需在桌面确认。已有聊天默认沿用其 Codex 配置。 [配置模板](docs/cw-connect.example.toml)

等待说明的图片按聊天保存。切回原聊天后发文字即可继续，或发「取消图片」清除当前聊天的待处理图片。图片和文字已经在同一条消息里时可直接提交。

进度间隔按微信私聊保存，切换 Codex 主机或聊天后继续使用已选间隔。发 `/progress default` 恢复 180 秒（每轮最多推送 2 次过程提醒）。桌面由独立 App Server 持有时，助手会按该间隔发送新记录的公开进展。工具调用按类别合并，结束时会带上尚未汇报的调用。用量字段取自该轮实际记录。微信助手重启后会恢复已有会话的监听，并补发重启期间漏掉的完成回复。

每轮以正式回复收尾。实网发送默认保留 2 秒最小间隔，并对单个 `context_token` 限制最多连续发出 5 条回复（可通过 `send_interval_ms`、`reply_token_limit` 调整）。微信拒收后台补发并返回 `ret=-2` 和 `prepare failed` 时，助手保存待发轮次并等待你在同一个私聊发送新消息。收到新的回复凭据后，助手先尝试回复当前消息。若微信仍拒收，则进入 `burst_window_secs` 的出站冷却（默认 24 小时，重启继续计时）。

桌面持有会话的写入锁时，默认权限下的提交在两分钟内复用该判断，继续使用原会话的队列。本机托管 daemon 的目标会话持续超时、且能确认所有已加载会话均空闲时，助手可以重启该 daemon。恢复后按消息 ID 核对待处理队列和已开始的轮次。后台无响应时，微信会给出处理步骤。

微信启动或接手的 Codex 会话空闲约 10 分钟后，Codex 后台会释放写入锁，桌面即可续聊。任务运行时仍会发送进展，空闲时微信只读会话状态。可以继续用 `/now`、`/status` 和 `/history` 查看同一会话。

`/bug_collect` 可由绑定的微信账号使用。ZIP 里的 `report.json` 记录运行环境和最近一次异常，`events.jsonl` 收录近两小时内最近的诊断事件。导出的字段限于事件、时间、状态和已知错误码。微信文件发送失败时，助手会把诊断包保存到本机数据目录的 `diagnostics` 文件夹，并回复文件路径。

## 多台主机和可选网关

由于个人微信的 ilink 助手同一时间仅支持绑定一个活跃机器人，CW-Connect 通过单窗口 SSH 路由管理多台机器。给每台远程主机配置可无交互登录的 SSH 别名，查验 SSH 主机公钥，并确认该主机的 Codex 已登录。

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

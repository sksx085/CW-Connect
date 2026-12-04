# CW-Connect HTTPS 网关

网关是可选组件。它在服务器上通过 HTTPS 接收带令牌的连接，再将 SSH 数据转发给配置内的 Codex 主机。OpenSSH 仍会校验目标主机的公钥，并使用机器人已有的 SSH 凭据登录。

## 启动

在 [GitHub Releases](https://github.com/sksx085/CW-Connect/releases) 下载独立的网关包，或从源码构建。

~~~sh
go build -trimpath -o cw-connect-gateway ./cmd/weixin-codex-gateway
~~~

将 [网关配置模板](gateway/gateway.example.json) 复制为 `gateway.json`，填写 TLS 证书、私钥、令牌路径和允许连接的 SSH 地址。网关和机器人同机时可用私有 CA 为回环地址签发证书，客户端通过 `--ca-file` 指定 CA 文件。

~~~sh
umask 077
openssl rand -hex 32 > gateway.token
./cw-connect-gateway serve --config gateway.json
~~~

修改 [SSH 配置模板](gateway/ssh_config.example)，然后用机器人的运行账户测试连接。

~~~sh
ssh -F /absolute/path/to/ssh_config -o BatchMode=yes -o StrictHostKeyChecking=yes my-mac-mini 'codex app-server daemon version'
~~~

在 `[projects.agent.options.shared_chat_hosts.mac-mini]` 中把 `ssh` 指向 SSH 别名，并把 `ssh_config` 指向这份配置。启动 CW-Connect 后，在原来的微信私聊用 `/switch_chat` 选择这台主机。

网关缺省绑定 `127.0.0.1:7366`。更新令牌或主机列表后重启网关。

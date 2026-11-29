# 原生双栈部署

安装脚本默认使用 IPv4。用 `--dual-stack` 在 IPv4 和 IPv6 上发布管理 TCP 端口及 ACME HTTP 端口。可用 `--bind-ipv4` 和 `--bind-ipv6` 分别选择宿主机地址，IPv6 地址不带方括号。用 `--domain` 指定有 A 和 AAAA 记录的规范 TLS 域名。如果选用 Let's Encrypt 且未指定域名，可用 `--dns-dual-stack` 启用 2DNS 双栈域名。Passim 将探测到的域名保存在数据目录中，让 TLS 域名和 WebAuthn RP 在重启后保持稳定。首次探测如果只有 IPv4，则保存只有 A 记录的域名。以后可通过显式指定域名切换。

安装器为启用双栈的服务使用独立的 Docker IPv6 bridge。原有的 `passim` bridge 和应用部署保留。Hysteria 提供独立的 **双栈网络** 设置。重建该应用后，Docker 同时提供 IPv6 UDP 入站和原生 IPv6 出站。订阅默认使用规范 TLS 域名。也可设置 **客户端域名**，让它通过 A 和 AAAA 指向该主机，TLS SNI 仍使用规范 TLS 域名。Docker 只发布该应用的 Hysteria UDP 端口。Hysteria 通过 HTTPS 认证用户，并验证证书。

升级时保留原管理端口、数据目录和 TLS 域名，以继续使用现有 Passkey、订阅链接及 Hub 节点地址。更改管理域名会更改 WebAuthn RP ID，需要在新域名重新注册 Passkey。使用旧域名的订阅地址和节点地址仍需要旧域名继续提供服务。若有意更改管理域名，之后重建 Hysteria，使认证回调使用新的 TLS 域名。

## 安装或升级

在拥有可路由公网 IPv4 和 IPv6 的 Linux 主机上使用 Docker Engine 28 或更新版本。两种地址族都要放通 Let's Encrypt HTTP-01 所需的 TCP 80、现有管理 TCP 端口及选定的 Hysteria UDP 端口。以下示例复用现有域名和数据目录。请选择包含双栈支持的镜像标签。

```sh
sudo bash install.sh --skip-docker --image "$PASSIM_TAG" --dual-stack \
  --port "$EXISTING_PORT" --domain "$EXISTING_TLS_DOMAIN" --data-dir "$EXISTING_DATA_DIR"
```

保留以上参数供以后重跑安装脚本。启用双栈时如果未选择新域名，安装器会复用现有的显式 `SSL_DOMAIN`。Passim 内置更新直接复制两组宿主机端口绑定、网络、证书设置及数据挂载。重建启用双栈的 Hysteria 时，`--bind-ipv4` 和 `--bind-ipv6` 也用于 UDP 绑定。安装器会保留旧 Passim 容器，直到新容器通过健康检查。若新容器启动失败，安装器会恢复旧容器。

新节点没有域名时，可用 `--dual-stack --dns-dual-stack` 代替 `--dual-stack --domain …`。绑定特定宿主机地址，或入站地址与出站地址不同时，应显式指定域名，并为入站地址配置 DNS。2DNS 域名根据探测到的出站地址生成。

现有 TLS 域名只有 IPv4 时，可保留该域名，将 **客户端域名** 设置为另一个含 A 和 AAAA 记录的域名，从而启用 Hysteria 双栈，并保留 WebAuthn RP ID。如果可以管理现有域名的 DNS，添加 AAAA 后也可用同一域名通过 IPv6 访问管理入口。之前生成的仅 IPv4 2DNS 域名仍只解析到 IPv4。

## 验证与回滚

```sh
docker port passim 8443/tcp
docker port passim 80/tcp
curl -4fsS "https://$TLS_DOMAIN:$MANAGEMENT_PORT/api/version"
curl -6fsS "https://$TLS_DOMAIN:$MANAGEMENT_PORT/api/version"
curl -4fsS "http://$TLS_DOMAIN/healthz"
curl -6fsS "http://$TLS_DOMAIN/healthz"
docker port "$HYSTERIA_CONTAINER" 443/udp
```

获取现有分享订阅，核对其中的 `server` 和 `sni`。让 Hysteria 客户端分别通过 IPv4 和 IPv6 连接，再通过该客户端访问仅支持 IPv6 的目标。运行 `cd passim && go test -tags=integration ./...` 执行 Go 回归测试。

切换前备份 Passim 数据目录，并保留旧镜像标签及原安装参数。回滚应用时关闭 **双栈网络** 并重建同一个 Hysteria 应用，保留用户与分享令牌。回滚管理入口时，使用原镜像、域名、端口、数据路径和 Docker 绑定重新安装。通过安装器回滚，避免让旧版内置更新程序重建双栈容器。只有旧版无法打开当前数据库时才恢复数据库备份。

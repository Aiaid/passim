# Native dual-stack deployment

The installer defaults to IPv4. Use `--dual-stack` to publish the management TCP port and ACME HTTP port on IPv4 and IPv6. `--bind-ipv4` and `--bind-ipv6` optionally select individual host addresses (without brackets). Use `--domain` for a canonical TLS hostname with A and AAAA records. `--dns-dual-stack` opts in to a 2DNS name when using Let's Encrypt without an explicit domain. Passim stores the discovered name in its data directory to keep the TLS hostname and WebAuthn relying party stable across restarts. If the first discovery finds only IPv4, the stored name has only an A record. Set an explicit domain to adopt a different name later.

The installer uses a separate IPv6-enabled Docker bridge for opt-in workloads. The existing `passim` bridge and existing app deployments stay in place. Hysteria has a separate **Dual-stack networking** setting. Rebuilding that app adds IPv6 UDP ingress and gives it native IPv6 egress through Docker. The subscription uses the canonical TLS domain by default. The optional **Client hostname** can point to the same host via A and AAAA while the TLS SNI stays on the canonical TLS domain. Docker publishes only the Hysteria UDP port for this app. Hysteria authenticates users over HTTPS with certificate verification enabled.

On upgrades retain the previous management port, data directory and TLS domain to keep existing Passkeys, subscription links and hub addresses working. A change of management hostname changes the WebAuthn RP ID and requires enrolling Passkeys at the new hostname. The old hostname must continue to be served for subscription URLs and node addresses that already refer to it. Rebuild Hysteria after a deliberate change of the management domain so it uses the new TLS hostname for its authentication callback.

## Install or upgrade

Use Linux Docker Engine 28 or later on a host with routed public IPv4 and IPv6. Allow TCP 80 in both families for Let's Encrypt HTTP-01, the current management TCP port, and the chosen Hysteria UDP port. The example reuses an existing hostname and data directory. Use an image tag that contains dual-stack support.

```sh
sudo bash install.sh --skip-docker --image "$PASSIM_TAG" --dual-stack \
  --port "$EXISTING_PORT" --domain "$EXISTING_TLS_DOMAIN" --data-dir "$EXISTING_DATA_DIR"
```

Keep these arguments for future installer runs. When enabling dual stack without choosing a new hostname, the installer reuses the existing explicit `SSL_DOMAIN`. Passim's in-app updater copies both host bindings, the network, certificate settings and data mount directly. `--bind-ipv4` and `--bind-ipv6` also apply to UDP when rebuilding an opted-in Hysteria app. The installer keeps the previous Passim container available until the replacement passes its health check and restores it if the new container fails to start.

For a new node without a hostname, use `--dual-stack --dns-dual-stack` in place of `--dual-stack --domain …`. For a deployment using a specific host address or separate ingress and egress addresses, use an explicit hostname with DNS records for the ingress addresses. A 2DNS name reflects the detected egress addresses.

With an existing IPv4-only TLS hostname, keep that hostname and set **Client hostname** to a separate A/AAAA hostname to enable dual-stack Hysteria without changing the WebAuthn RP ID. To also reach management over IPv6 with the existing hostname, add an AAAA record if you manage its DNS. A previously generated IPv4-only 2DNS name continues to resolve only to IPv4.

## Verify and roll back

```sh
docker port passim 8443/tcp
docker port passim 80/tcp
curl -4fsS "https://$TLS_DOMAIN:$MANAGEMENT_PORT/api/version"
curl -6fsS "https://$TLS_DOMAIN:$MANAGEMENT_PORT/api/version"
curl -4fsS "http://$TLS_DOMAIN/healthz"
curl -6fsS "http://$TLS_DOMAIN/healthz"
docker port "$HYSTERIA_CONTAINER" 443/udp
```

Fetch the existing share subscription and verify it contains the intended `server` and `sni`. Connect with a Hysteria client from each IP family, then make a request through that client to an IPv6-only destination. Run the Go regressions with `cd passim && go test -tags=integration ./...`.

Back up the Passim data directory and retain the old image tag and exact installer arguments before switching. To roll back the app, turn off **Dual-stack networking** and rebuild the same app, preserving its users and share token. To roll back management, reinstall using the previous image, hostname, port, data path and original Docker bindings. Roll back from the installer rather than asking an older update helper to recreate a dual-stack container. Restore a database backup only if the earlier release cannot open the current database.

# ADR · 去中心化 WAN 传输与中继路线

**状态**　已采纳（2026-12-22，替代 2026-12-20 架构审查中的自建中继草案，作为 Batch 4 开工前提）

## 背景

早期跨平台架构评审曾提出优先使用自建中继，并预研过一套零信任 UDP 中继原型 `internal/relay`（约 1047 行，未接线）。两者存在两方面冲突：

1. **运营与产品前提变化**：维护者不长期托管大流量媒体中继服务器，当前个人 VPS 仅作短期信令过渡，长期目标是不绑定任何单一中心化服务器。
2. **协议生态与 Pion 边界冲突**：自研二进制 UDP 转发协议无法接入 Cloudflare Realtime TURN、自建 `coturn` 或第三方标准 TURN 服务，还需要在 Pion WebRTC 下层维护非标准 `net.PacketConn` 适配与自定义路径证明。

## 决策

### 1. 信令层：可插拔、支持无服务器直连

1. 短期继续通过多 Profile 机制（[signal_profiles.go](../cmd/landremote/signal_profiles.go)、[profiles.go](../internal/rendezvous/profiles.go)）接入自建 `landremote-signal` 或用户自填的外部信令地址。
2. Batch 4 接通 [direct.go](../internal/rendezvous/direct.go) 的已配对直连信令，使设备在 LAN、公网 IPv6 或 Tailscale / WireGuard / EasyTier 等组网环境下完全不依赖信令服务器即可完成握手与建连。
3. 远期如仍需低维护公网信令，优先评估无服务器实现（如 Cloudflare Workers + Durable Objects），与客户端现有 WSS 协议解耦。

### 2. 媒体层：P2P / Mesh 优先，标准 TURN 可选兜底

1. **直连优先**：默认保留现有 LANv1 强校验；启用 WAN 路线后，优先尝试公网 IPv6 直连与 IPv4 STUN 打洞。
2. **Mesh / 虚拟网卡显式放行**：接通 [candidates.go](../internal/rendezvous/candidates.go) 的 `CandidateFilter`，允许用户在配置中显式勾选 Tailscale / ZeroTier / WireGuard / EasyTier 等虚拟接口作为媒体候选出口，默认继续拒绝代理 TUN 与未授权虚拟网卡。
3. **中继兜底一律走标准 STUN/TURN（RFC 8489 / RFC 8656）**：通过 Pion 原生 `webrtc.Configuration.ICEServers` 与 `ICETransportPolicyRelay` 接入用户自备或第三方标准 TURN（支持 TURN/UDP 与 TURN/TLS 443 端口穿透，例如 Cloudflare Realtime TURN 或自建 `coturn` / `pion/turn`）。继续保持端到端 DTLS-SRTP，任何中继节点均不可解密媒体与键鼠控制。

### 3. 立即移除未接线的自研 `internal/relay`

在采纳本 ADR 的同一提交中删除 `internal/relay/`，避免未接线且已确定不采用的协议原型误导后续开发与维护。原有设计中关于**短票据最小权限、设备公钥绑定、拒绝开放转发与限速**的约束保留到未来 TURN REST 凭据签发设计中。

## 退出 / 复审条件

Batch 4 完成 `direct.go`、`candidates.go` 与标准 `ICEServers`（含 `WANv2` 路径证明与 HUD 路径标签）接线并验证 IPv6 直连、Mesh 接口与标准 TURN 中继后复审本 ADR。

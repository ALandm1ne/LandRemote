import SwiftUI
import LandRemoteCore

private extension SessionNetworkStats {
    var latency: String { rttMs < 0 ? "—" : "\(rttMs) ms" }
    var loss: String { String(format: "%.2f%%", lossPct) }
    var rate: String { String(format: "%.1f Mbps", Double(rxBitrateBps) / 1e6) }
    var duration: String {
        let seconds = durationMs / 1_000
        return String(format: "%02lld:%02lld:%02lld", seconds / 3600, seconds / 60 % 60, seconds % 60)
    }
}

struct NetworkHUD: View {
    @ObservedObject var owner: SceneOwner

    var body: some View {
        VStack(alignment: .leading, spacing: 3) {
            if let s = owner.stats {
                HStack(spacing: 8) {
                    Text(s.latency).foregroundStyle(s.rttMs > 100 ? Palette.warning : Palette.accent)
                    Text(s.rate)
                }
                HStack(spacing: 8) {
                    Text(String(format: "%.0f FPS", owner.presentation?.fps ?? 0))
                    Text("丢包 \(s.loss)")
                }
            } else {
                Text("正在采样…")
            }
        }
        .font(.caption2.monospacedDigit().weight(.medium))
        .foregroundStyle(.white)
        .padding(.horizontal, 10).padding(.vertical, 7)
        .background(.black.opacity(0.62), in: RoundedRectangle(cornerRadius: 10))
        .accessibilityElement(children: .combine)
    }
}

struct NetworkDetails: View {
    @ObservedObject var owner: SceneOwner
    @Binding var showHUD: Bool

    var body: some View {
        Form {
            Toggle("常驻显示网络状态", isOn: $showHUD)
            if let stats = owner.stats {
                Section("连接") {
                    LabeledContent("时长", value: stats.duration)
                    LabeledContent("网络", value: owner.path.label)
                    LabeledContent("传输路径", value: stats.transportPath.isEmpty ? "未知" : stats.transportPath)
                    LabeledContent("往返延迟", value: stats.latency)
                    LabeledContent("丢包率", value: stats.loss)
                    LabeledContent("实际接收码率", value: stats.rate)
                    LabeledContent("目标码率", value: stats.targetBitrateMbps == 0 ? "自动" : "\(stats.targetBitrateMbps) Mbps")
                }
                source(stats)
            } else {
                Text("等待网络统计数据…")
            }
            if let local = owner.presentation {
                Section("本机解码与显示") {
                    if owner.audioUnavailable { Text("本机声音播放失败").foregroundStyle(Palette.warning) }
                    LabeledContent("视频尺寸", value: "\(local.width)×\(local.height)")
                    LabeledContent("Metal 呈现", value: String(format: "%.1f FPS", local.fps))
                    LabeledContent("接收至呈现", value: local.meanLatencyMs.map { String(format: "%.1f ms", $0) } ?? "—")
                    LabeledContent("已呈现帧数", value: String(local.presented))
                    LabeledContent("本机丢帧", value: String(local.dropped))
                    LabeledContent("温控上限", value: "\(owner.fps) FPS")
                }
            }
        }
        .monospacedDigit()
        .navigationTitle("网络状态")
        .navigationBarTitleDisplayMode(.inline)
    }

    private func source(_ s: SessionNetworkStats) -> some View {
        Section("被控端") {
            LabeledContent("捕获方式", value: s.capturePath.isEmpty ? "未知" : s.capturePath)
            LabeledContent("编解码器", value: s.codec.uppercased())
            LabeledContent("H.264 级别", value: s.h264Level == 0 ? "—" : String(format: "%.1f", Double(s.h264Level) / 10))
            LabeledContent("接收帧率", value: String(format: "%.1f FPS", s.rxFPS))
            LabeledContent("请求帧率", value: s.requestedFPSCap == 0 ? "自动" : "\(s.requestedFPSCap) FPS")
            LabeledContent("有效帧率上限", value: s.effectiveFPSCap == 0 ? "—" : "\(s.effectiveFPSCap) FPS")
            LabeledContent("当前分辨率上限", value: s.maxFPSForRes == 0 ? "—" : "\(s.maxFPSForRes) FPS")
            LabeledContent("音频", value: !s.audioEnabled ? "未启用" : s.audioMuted ? "已静音" :
                            s.audioActive ? "Opus · 48 kHz · 立体声" : "等待音频流")
        }
    }
}

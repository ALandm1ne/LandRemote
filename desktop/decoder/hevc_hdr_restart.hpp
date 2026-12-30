#pragma once
#include "remote_video_decoder.h"
#include <array>

// VideoAU2 carries an IDR hint, but no verified-restart flag. For the legacy
// Quick SDR sink only, preflight the same single-layer, single-slice Main 10
// restart subset as winmedia's inspector. Never elevate this to a guard proof.
namespace landremote::decoder::hevc {

class Header {
    std::array<uint8_t, 128> data_{};
    int pos_ = 0, end_ = 0;
    bool valid_ = true;
public:
    explicit Header(QByteArrayView nal) {
        // Check emulation prevention through the whole NAL. Retain just the
        // bounded syntax prefix, excluding rbsp_stop_one_bit for short units.
        while (!nal.empty() && !nal.back()) nal.chop(1);
        if (nal.empty()) { valid_ = false; return; }
        int zeros = 0;
        size_t count = 0;
        for (qsizetype i = 0; i < nal.size(); ++i) {
            const auto b = uint8_t(nal[i]);
            if (zeros == 2 && b <= 3) {
                if (b != 3 || i + 1 == nal.size() || uint8_t(nal[i + 1]) > 3) { valid_ = false; return; }
                zeros = 0;
                continue;
            }
            if (count < data_.size()) data_[count] = b;
            ++count;
            zeros = b ? 0 : zeros + 1;
        }
        end_ = int(std::min(count, data_.size()) * 8);
        if (count <= data_.size()) {
            --end_;
            for (auto b = data_[count - 1]; !(b & 1); b >>= 1) --end_;
        }
    }
    bool has(int n = 0) const { return valid_ && n <= end_ - pos_; }
    uint32_t read(int n) {
        if (n < 0 || n > 32 || !has(n)) { valid_ = false; return 0; }
        uint32_t result = 0;
        while (n--) {
            result = (result << 1) | ((data_[pos_ / 8] >> (7 - pos_ % 8)) & 1);
            ++pos_;
        }
        return result;
    }
    uint32_t ue(uint32_t limit) {
        int zeros = 0;
        while (!read(1)) {
            if (!valid_ || ++zeros > 31) { valid_ = false; return 0; }
        }
        const auto value = (1u << zeros) - 1 + read(zeros);
        if (value > limit) { valid_ = false; return 0; }
        return value;
    }
    bool main10() {
        if (read(8) != 2) return false; // Main tier, Main 10
        read(32); // compatible profiles
        if (read(2) != 2) return false; // progressive, not interlaced
        read(32); read(14);
        return read(8) == 153;
    }
    void ordering() {
        read(1);
        ue(5); ue(0); ue(UINT32_MAX - 1); // DPB, no reorder, latency
    }
    bool sps(uint32_t vps, uint32_t &id, const VideoStreamConfig &cfg) {
        if (read(4) != vps || read(4) != 1 || !main10()) return false;
        id = ue(15);
        if (ue(3) != 1) return false;
        const auto w = ue(4096), h = ue(2304);
        uint32_t x = 0, y = 0, right = 0, bottom = 0;
        if (read(1)) {
            x = 2 * ue(w); right = 2 * ue(w);
            y = 2 * ue(h); bottom = 2 * ue(h);
        }
        if ((w | h) & 1 || w * h > 8912896 || x + right >= w || y + bottom >= h ||
            w - x - right > 3840 || h - y - bottom > 2160) return false;
        if (cfg.visibleW && (cfg.codedW != w || cfg.codedH != h || cfg.visibleX != x ||
            cfg.visibleY != y || cfg.visibleW != w - x - right || cfg.visibleH != h - y - bottom)) return false;
        if (ue(2) != 2 || ue(2) != 2) return false;
        const int pocBits = int(ue(12)) + 4;
        ordering();
        for (int i = 0; i < 6; ++i) ue(6); // block and transform sizes
        if (read(1) && read(1)) return false; // custom scaling lists
        read(2);
        if (read(1)) return false; // PCM
        for (uint32_t i = 0, n = ue(16); i < n; ++i) {
            if (i && read(1)) return false; // predicted short-term RPS
            const auto negative = ue(6), positive = ue(6);
            for (auto refs = negative + positive; refs; --refs) { ue(32767); read(1); }
        }
        if (read(1)) for (auto n = ue(6); n; --n) read(pocBits + 1);
        read(2);
        if (!read(1)) return false; // VUI required
        if (read(1) && read(8) == 255) read(32);
        if (read(1)) read(1);
        if (!read(1)) return false;
        read(3);
        if (read(1) || !read(1) || read(24) != 0x091009) return false; // limited 2020/PQ
        if (read(1)) { ue(0); ue(0); }
        read(1); // neutral_chroma_indication_flag
        return !read(1) && has(4); // field_seq_flag
    }
};

inline bool hdrRestart(QByteArrayView au, const VideoStreamConfig &cfg)
{
    if (au.size() > 4194304 || au.size() > cfg.maxAU) return false;
    const QByteArrayView start("\0\0\1", 3);
    uint32_t vps = 0, sps = 0, pps = 0;
    int sets = 0, extra = 0;
    bool output = false, picture = false;
    for (int count = 0; !au.empty(); ++count) {
        if (count >= 64) return false;
        if (au.startsWith(QByteArrayView("\0\0\0\1", 4))) au = au.sliced(4);
        else if (au.startsWith(start)) au = au.sliced(3);
        else return false;
        auto end = au.indexOf(start);
        if (end < 0) end = au.size();
        else if (end && !au[end - 1]) --end;
        const auto nal = au.first(end);
        au = au.sliced(end);
        if (nal.size() < 3 || (uint8_t(nal[0]) & 0x81) || nal[1] != 1) return false;
        const int kind = uint8_t(nal[0]) >> 1;
        if (kind >= 32 && kind <= 34 && (picture || nal.size() > 65536 || kind != 32 + sets)) return false;
        Header r(nal.sliced(2));
        switch (kind) {
        case 32:
            vps = r.read(4);
            r.read(2);
            if (r.read(6) || r.read(4) != 1 || r.read(16) != 0xffff || !r.main10()) return false;
            r.ordering();
            if (r.read(6) || r.ue(0) || !r.has(2)) return false;
            ++sets;
            break;
        case 33:
            if (!r.sps(vps, sps, cfg)) return false;
            ++sets;
            break;
        case 34:
            pps = r.ue(63);
            if (r.ue(15) != sps) return false;
            r.read(1);
            output = r.read(1);
            extra = int(r.read(3));
            if (!r.has(23)) return false;
            ++sets;
            break;
        case 19: case 20:
            if (picture || sets != 3 || !r.read(1)) return false;
            r.read(1);
            if (r.ue(63) != pps) return false;
            r.read(extra);
            if (r.ue(2) != 2 || (output && !r.read(1)) || !r.has(8)) return false;
            picture = true;
            break;
        case 35: case 39: case 40:
            if ((kind == 35 && count) || (kind == 40) != picture) return false;
            break;
        case 38: break;
        default: return false;
        }
        if (!r.has()) return false;
    }
    return picture;
}
} // namespace landremote::decoder::hevc

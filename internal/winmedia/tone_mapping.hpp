#pragma once
#include <cmath>

// Shared by capture and decoder. White is a validated absolute luminance
// (40..1000 nits). Recompute only on white-level changes, never per pixel.
namespace lrcolor {
inline float shoulderParameter(float whiteNits) {
    double lo = 0, hi = 128;
    for (int i = 0; i < 48; ++i) {
        const double a = (lo + hi) / 2;
        if (std::log1p(a * (10000.0 / whiteNits - 0.6)) > 0.4 * a)
            lo = a;
        else
            hi = a;
    }
    return float((lo + hi) / 2);
}

constexpr char toneMappingShader[] = R"hlsl(
static const float3 k709 = float3(0.2126, 0.7152, 0.0722);
static const float3x3 to709 = float3x3(
     1.660491, -0.587641, -0.072850,
    -0.124550,  1.132900, -0.008349,
    -0.018151, -0.100579,  1.118730);
float3 compressGamut(float3 rgb, float3 weights, float peak) {
    float y = clamp(dot(rgb, weights), 0.0, peak);
    float3 d = rgb - y;
    float3 bound = d > 0 ? peak - y : y;
    float3 t = d == 0 ? 1.0 : bound / max(abs(d), 1e-20);
    return clamp(y + min(1.0, min(t.x, min(t.y, t.z))) * d, 0.0, peak);
}
float3 mapSDR(float3 nits, float whiteNits, float shoulder) {
    float3 rgb = nits / whiteNits;
    float y = dot(rgb, k709);
    if (y <= 1e-6) return 0;
    float x = min(y, 10000.0 / whiteNits);
    float mapped = x <= 0.6 ? x : 0.6 + log(1.0 + shoulder * (x - 0.6)) / shoulder;
    float3 t = compressGamut(rgb * (mapped / y), k709, 1.0);
    return t < 0.018 ? 4.5 * t : 1.099 * pow(t, 0.45) - 0.099;
}
)hlsl";
} // namespace lrcolor

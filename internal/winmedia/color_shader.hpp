#pragma once

// Only these built-in compute kernels are passed to the system HLSL compiler.
// The first dispatch writes Y and full-resolution nonlinear chroma. The second
// consumes the latter after unbinding Y, avoiding aliases between video planes.
namespace lrcolor {
constexpr char conversionShader[] = R"hlsl(
cbuffer Params : register(b0) {
    int2 sourceSize, codedSize;
    int2 origin, extent;
    uint pqSource, hdrOutput;
    float whiteNits, shoulder;
};
Texture2D<float4> desktop : register(t0);
Texture2D<float2> chroma : register(t1);
RWTexture2D<uint> yPlane : register(u0);
RWTexture2D<float2> chromaOut : register(u1);
RWTexture2D<uint2> uvPlane : register(u2);

static const float3 k2020 = float3(0.2627, 0.6780, 0.0593);
static const float3x3 to2020 = float3x3(
    0.627404, 0.329283, 0.043313,
    0.069097, 0.919540, 0.011362,
    0.016391, 0.088013, 0.895595);
static const float m1 = 2610.0 / 16384.0, m2 = 2523.0 / 32.0;
static const float c1 = 3424.0 / 4096.0, c2 = 2413.0 / 128.0, c3 = 2392.0 / 128.0;
float3 pqEncode(float3 nits) {
    float3 p = pow(saturate(nits / 10000.0), m1);
    return pow((c1 + c2 * p) / (1.0 + c3 * p), m2);
}
float3 pqDecode(float3 code) {
    float3 p = pow(saturate(code), 1.0 / m2);
    return 10000.0 * pow(max(p - c1, 0.0) / max(c2 - c3 * p, 1e-6), 1.0 / m1);
}
float3 readNits(int2 p) {
    float3 rgb = desktop.Load(int3(clamp(p, int2(0,0), sourceSize - 1), 0)).rgb;
    // Preserve negative scRGB and extended highlights until gamut conversion.
    rgb = isfinite(rgb) ? rgb : 0.0;
    return pqSource ? pqDecode(rgb) : rgb * 80.0;
}
float3 scaledNits(int2 p) {
    float3 nits = 0;
    if (all(extent == sourceSize)) {
        nits = readNits(p);
    } else {
        float2 q = (float2(p) + 0.5) * float2(sourceSize) / float2(extent) - 0.5;
        int2 i = int2(floor(q));
        float2 f = frac(q);
        nits = lerp(lerp(readNits(i), readNits(i + int2(1,0)), f.x),
                    lerp(readNits(i + int2(0,1)), readNits(i + 1), f.x), f.y);
    }
    return nits;
}
bool inImage(int2 p) { return all(p >= origin) && all(p < origin + extent); }

[numthreads(16,16,1)]
void convert(uint3 id : SV_DispatchThreadID) {
    int2 p = int2(id.xy);
    if (any(p >= codedSize)) return;
    float3 rgb = 0;
    if (inImage(p)) {
        if (pqSource && hdrOutput && all(extent == sourceSize)) {
            // No scaling or gamut change. Keep the original PQ codes.
            rgb = desktop.Load(int3(p - origin, 0)).rgb;
        } else if (hdrOutput) {
            float3 nits = scaledNits(p - origin);
            float3 wide = pqSource ? nits : mul(to2020, nits);
            rgb = pqEncode(compressGamut(wide, k2020, 10000.0));
        } else {
            float3 nits = scaledNits(p - origin);
            rgb = mapSDR(pqSource ? mul(to709, nits) : nits, whiteNits, shoulder);
        }
    }
    float y = saturate(dot(rgb, hdrOutput ? k2020 : k709));
    yPlane[p] = hdrOutput ? (uint(round(64.0 + 876.0 * y)) << 6) : uint(round(16.0 + 219.0 * y));
    chromaOut[p] = (rgb.br - y) / (hdrOutput ? float2(1.8814, 1.4746) : float2(1.8556, 1.5748));
}
float2 cbcr(int2 p) {
    return chroma.Load(int3(clamp(p, origin, origin + extent - 1), 0));
}
float2 horizontal(int2 p) {
    return cbcr(p - int2(1,0)) + 2.0 * cbcr(p) + cbcr(p + int2(1,0));
}
[numthreads(16,16,1)]
void subsample(uint3 id : SV_DispatchThreadID) {
    int2 p = int2(id.xy) * 2;
    if (any(p >= codedSize)) return;
    // Left siting at (2u,2v+0.5). Keep the black border neutral.
    float2 uv = inImage(p) ? (horizontal(p) + horizontal(p + int2(0,1))) / 8.0 : 0.0;
    uv = clamp(uv, -0.5, 0.5);
    uvPlane[id.xy] = hdrOutput ? (uint2(round(512.0 + 896.0 * uv)) << 6)
                               : uint2(round(128.0 + 224.0 * uv));
}
)hlsl";
} // namespace lrcolor

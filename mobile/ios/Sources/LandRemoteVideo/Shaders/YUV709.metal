#include <metal_stdlib>
using namespace metal;

struct VideoVertex {
    float4 position [[position]];
    float2 texCoord;
};

vertex VideoVertex lrVideoVertex(uint index [[vertex_id]]) {
    // Full viewport triangle. Texture (0,0) is at the top left.
    const float2 corner = float2((index << 1) & 2, index & 2);
    return {float4(corner * float2(2, -2) + float2(-1, 1), 0, 1), corner};
}

static float2 samplePoint(float2 point, float4 aperture, texture2d<float> plane) {
    const float2 halfTexel = 0.5f / float2(plane.get_width(), plane.get_height());
    return clamp(aperture.xy + point * aperture.zw,
                 aperture.xy + halfTexel, aperture.xy + aperture.zw - halfTexel);
}

fragment float4 lrYUV709(VideoVertex in [[stage_in]],
                         texture2d<float> yPlane [[texture(0)]],
                         texture2d<float> uvPlane [[texture(1)]],
                         constant float4 &aperture [[buffer(0)]],
                         constant uint &fullRange [[buffer(1)]]) {
    constexpr sampler bilinear(coord::normalized, address::clamp_to_edge, filter::linear);
    float y = yPlane.sample(bilinear, samplePoint(in.texCoord, aperture, yPlane)).r;
    float2 cbcr = uvPlane.sample(bilinear, samplePoint(in.texCoord, aperture, uvPlane)).rg;
    y = fullRange ? y : (255.0f * y - 16.0f) / 219.0f;
    cbcr = (255.0f * cbcr - 128.0f) / (fullRange ? 255.0f : 224.0f);
    const float3 rgb = saturate(float3(y + 1.5748f * cbcr.y,
                                       y - 0.187324f * cbcr.x - 0.468124f * cbcr.y,
                                       y + 1.8556f * cbcr.x));
    // Invert BT.709 OETF. The BGRA8Unorm_sRGB render target encodes linear RGB.
    const float3 linear = select(pow((rgb + 0.099f) / 1.099f, float3(1.0f / 0.45f)),
                                 rgb / 4.5f, rgb < 0.081f);
    return float4(linear, 1.0f);
}

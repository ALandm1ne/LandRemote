// V, U, Y, A in a UINT carrier. Only the visible aperture is uploaded.
Texture2D<uint4> Packed : register(t0);
cbuffer ConvertParams : register(b0)
{
    int4 K0;       // ky, krv, kgu, kgv
    int4 K1;       // kbu, bias, texture width and height
    int4 Crop;     // x, y, width, height relative to the visible image
    uint4 Flags;   // bottom up, scale, target width and height
};

float4 VSMain(uint vertex : SV_VertexID) : SV_Position
{
    return float4(vertex == 1 ? 3.0 : -1.0, vertex == 2 ? -3.0 : 1.0, 0.0, 1.0);
}

float3 ConvertPixel(int2 pos)
{
    if (Flags.x != 0)
        pos.y = K1.w - 1 - pos.y;
    uint4 p = Packed.Load(int3(pos, 0));
    int v = int(p.x) - 128;
    int u = int(p.y) - 128;
    int l = int(p.z) * K0.x + K1.y;
    int3 rgb = int3((l + v * K0.y) >> 16,
                    (l - u * K0.z - v * K0.w) >> 16,
                    (l + u * K1.x) >> 16);
    return float3(clamp(rgb, 0, 255)) / 255.0;
}

float4 PSMain(float4 pixel : SV_Position) : SV_Target
{
    if (Flags.y == 0)
        return float4(ConvertPixel(Crop.xy + int2(pixel.xy)), 1.0);

    // SV_Position already includes the destination half-pixel offset.
    float2 source = Crop.xy + pixel.xy * Crop.zw / float2(Flags.zw) - 0.5;
    int2 base = int2(floor(source));
    int2 last = Crop.xy + Crop.zw - 1;
    int2 lo = clamp(base, Crop.xy, last);
    int2 hi = clamp(base + 1, Crop.xy, last);
    float2 t = frac(source);
    float3 row0 = lerp(ConvertPixel(lo), ConvertPixel(int2(hi.x, lo.y)), t.x);
    float3 row1 = lerp(ConvertPixel(int2(lo.x, hi.y)), ConvertPixel(hi), t.x);
    return float4(lerp(row0, row1, t.y), 1.0);
}

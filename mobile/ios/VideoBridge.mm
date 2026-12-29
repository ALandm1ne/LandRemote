#import "VideoBridge.h"

#import <CoreMedia/CoreMedia.h>
#import <CoreVideo/CoreVideo.h>
#import <Metal/Metal.h>
#import <VideoToolbox/VideoToolbox.h>
#import <simd/simd.h>

#include <algorithm>
#include <atomic>
#include <cmath>
#include <cstring>
#include <vector>

namespace {

// Go has already checked the SPS, PPS, DPB and negotiated budget. Keep borrowed
// parameter-set spans only until CMVideoFormatDescription has consumed them.
struct AccessUnit {
    const uint8_t *sets[2] = {};
    size_t lengths[2] = {};
    size_t avccBytes = 0;
    bool hasIDR = false;
    bool hasDelta = false;
};

template<class Visitor>
bool splitAnnexB(NSData *data, Visitor visit) {
    const auto *p = static_cast<const uint8_t *>(data.bytes);
    const auto *end = p + data.length;
    const uint8_t *start = nullptr;
    size_t zeros = 0;
    for (auto *cursor = p; cursor < end; ++cursor) {
        if (*cursor == 0) {
            ++zeros;
            continue;
        }
        if (*cursor == 1 && zeros >= 2) { // 00 00 01 or 00 00 00 01
            if (start && !visit(start, size_t(cursor - start) - zeros)) return false;
            start = cursor + 1;
        } else if (!start) {
            return false;
        }
        zeros = 0;
    }
    return start && visit(start, size_t(end - start) - zeros);
}

bool inspect(NSData *data, bool idr, AccessUnit &au) {
    const bool valid = splitAnnexB(data, [&](const uint8_t *p, size_t length) {
        if (length < 2 || (p[0] & 0x80)) return false;
        const unsigned type = p[0] & 31;
        switch (type) {
            case 7:
            case 8: {
                const unsigned index = type - 7;
                if (!idr || au.hasIDR || au.sets[index] || (index && !au.sets[0]) ||
                    length > UINT16_MAX) return false;
                au.sets[index] = p;
                au.lengths[index] = length;
                return true;
            }
            case 5:
                if (!au.sets[1] || !(p[0] & 0x60)) return false;
                au.hasIDR = true;
                break;
            case 1:
                au.hasDelta = true;
                break;
            case 6: case 9: case 10: case 11: case 12:
                break;
            default:
                return false;
        }
        au.avccBytes += 4 + length;
        return true;
    });
    return valid && au.hasIDR == idr && au.hasDelta != idr;
}

// Allocate the exact block once, then write the AVCC length and bytes directly
// into CoreMedia storage. No interim joined NSData or second payload copy.
CMSampleBufferRef makeSample(NSData *data, const AccessUnit &au,
                             CMVideoFormatDescriptionRef format) {
    CMBlockBufferRef block = nullptr;
    if (CMBlockBufferCreateWithMemoryBlock(kCFAllocatorDefault, nullptr, au.avccBytes,
            kCFAllocatorDefault, nullptr, 0, au.avccBytes, kCMBlockBufferAssureMemoryNowFlag,
            &block) != noErr) return nullptr;

    char *out = nullptr;
    size_t remaining = 0;
    CMSampleBufferRef sample = nullptr;
    if (CMBlockBufferGetDataPointer(block, 0, &remaining, nullptr, &out) == noErr &&
        remaining == au.avccBytes &&
        splitAnnexB(data, [&](const uint8_t *p, size_t length) {
            if (!length) return false;
            if ((p[0] & 31) == 7 || (p[0] & 31) == 8) return true;
            if (length + 4 > remaining) return false;
            const uint32_t bigEndianLength = CFSwapInt32HostToBig(uint32_t(length));
            std::memcpy(out, &bigEndianLength, 4);
            std::memcpy(out + 4, p, length);
            out += length + 4;
            remaining -= length + 4;
            return true;
        }) && remaining == 0) {
        if (CMSampleBufferCreateReady(kCFAllocatorDefault, block, format, 1, 0, nullptr,
                                      1, &au.avccBytes, &sample) != noErr) sample = nullptr;
    }
    CFRelease(block);
    if (sample && !au.hasIDR) {
        auto attachments = CMSampleBufferGetSampleAttachmentsArray(sample, true);
        if (attachments && CFArrayGetCount(attachments)) {
            auto info = (CFMutableDictionaryRef)CFArrayGetValueAtIndex(attachments, 0);
            CFDictionarySetValue(info, kCMSampleAttachmentKey_NotSync, kCFBooleanTrue);
        }
    }
    return sample;
}

struct VideoLayout {
    CGSize coded;
    CGRect visible;
    bool full;

    OSType pixelFormat() const {
        return full ? kCVPixelFormatType_420YpCbCr8BiPlanarFullRange
                    : kCVPixelFormatType_420YpCbCr8BiPlanarVideoRange;
    }

    bool valid() const {
        for (CGFloat x : {coded.width, coded.height, visible.origin.x, visible.origin.y,
                          visible.size.width, visible.size.height}) {
            if (!std::isfinite(x) || x < 0 || std::fmod(x, 2.0) != 0) return false;
        }
        return std::max(coded.width, coded.height) <= 3840 && std::min(coded.width, coded.height) <= 2160 &&
               visible.size.width >= 2 && visible.size.height >= 2 &&
               CGRectContainsRect(CGRectMake(0, 0, coded.width, coded.height), visible);
    }

    bool checkAperture(CMVideoFormatDescriptionRef desc) const {
        const auto size = CMVideoFormatDescriptionGetDimensions(desc);
        const CGRect clean = CMVideoFormatDescriptionGetCleanAperture(desc, true);
        // VT can also materialize the exact cropped image without coded padding.
        if (size.width == coded.width && size.height == coded.height)
            return CGRectEqualToRect(clean, visible);
        return size.width == visible.size.width && size.height == visible.size.height &&
               CGRectEqualToRect(clean, CGRectMake(0, 0, size.width, size.height));
    }

    bool checkImage(CVPixelBufferRef image, simd_float4 &crop) const {
        const size_t width = CVPixelBufferGetWidth(image);
        const size_t height = CVPixelBufferGetHeight(image);
        if (!width || !height || CVPixelBufferGetPixelFormatType(image) != pixelFormat() ||
            !CVPixelBufferIsPlanar(image) || CVPixelBufferGetPlaneCount(image) != 2 ||
            CVPixelBufferGetWidthOfPlane(image, 0) != width ||
            CVPixelBufferGetHeightOfPlane(image, 0) != height ||
            CVPixelBufferGetWidthOfPlane(image, 1) * 2 != width ||
            CVPixelBufferGetHeightOfPlane(image, 1) * 2 != height ||
            CVPixelBufferGetBytesPerRowOfPlane(image, 0) < width ||
            CVPixelBufferGetBytesPerRowOfPlane(image, 1) < width ||
            !CVPixelBufferGetIOSurface(image)) return false;

        auto matches = [&](CFStringRef key, CFStringRef expected) {
            auto value = CVBufferCopyAttachment(image, key, nullptr);
            if (!value) return true; // M1 already validated BT.709 in the stream.
            const bool ok = CFEqual(value, expected);
            CFRelease(value);
            return ok;
        };
        if (!matches(kCVImageBufferYCbCrMatrixKey, kCVImageBufferYCbCrMatrix_ITU_R_709_2) ||
            !matches(kCVImageBufferColorPrimariesKey, kCVImageBufferColorPrimaries_ITU_R_709_2) ||
            !matches(kCVImageBufferTransferFunctionKey, kCVImageBufferTransferFunction_ITU_R_709_2))
            return false;

        CMVideoFormatDescriptionRef actual = nullptr;
        if (CMVideoFormatDescriptionCreateForImageBuffer(kCFAllocatorDefault, image, &actual)
            != noErr) return false;
        const bool ok = checkAperture(actual);
        const CGRect clean = CMVideoFormatDescriptionGetCleanAperture(actual, true);
        CFRelease(actual);
        if (!ok) return false;
        crop = simd_make_float4(float(clean.origin.x / width), float(clean.origin.y / height),
                                float(clean.size.width / width), float(clean.size.height / height));
        return true;
    }

    MTLViewport fit(id<MTLTexture> texture) const {
        const uint64_t w = texture.width, h = texture.height;
        const uint64_t sw = visible.size.width, sh = visible.size.height;
        const uint64_t dw = std::max<uint64_t>(1, std::min(w, h * sw / sh));
        const uint64_t dh = std::max<uint64_t>(1, std::min(h, w * sh / sw));
        return {double((w - dw) / 2), double((h - dh) / 2), double(dw), double(dh), 0, 1};
    }
};

CMVideoFormatDescriptionRef makeFormat(const uint8_t **sets, const size_t *lengths,
                                       const VideoLayout &layout) {
    CMVideoFormatDescriptionRef format = nullptr;
    if (CMVideoFormatDescriptionCreateFromH264ParameterSets(kCFAllocatorDefault,
            2, sets, lengths, 4, &format) != noErr) return nullptr;
    auto range = CMFormatDescriptionGetExtension(format, kCMFormatDescriptionExtension_FullRangeVideo);
    if (!layout.checkAperture(format) ||
        (range && !CFEqual(range, layout.full ? kCFBooleanTrue : kCFBooleanFalse))) {
        CFRelease(format);
        return nullptr;
    }
    return format;
}

VTDecompressionSessionRef makeHardwareSession(CMVideoFormatDescriptionRef format,
                                              const VideoLayout &layout) {
    // These two public hardware enforcement/attestation keys require iOS 17.
    // VTIsHardwareDecodeSupported alone cannot rule out a software session.
    if (@available(iOS 17.0, *)) {
        NSDictionary *spec = @{
            (__bridge NSString *)kVTVideoDecoderSpecification_RequireHardwareAcceleratedVideoDecoder:
                (__bridge id)kCFBooleanTrue
        };
        NSDictionary *attrs = @{
            (__bridge NSString *)kCVPixelBufferPixelFormatTypeKey: @(layout.pixelFormat()),
            (__bridge NSString *)kCVPixelBufferMetalCompatibilityKey: @YES,
            (__bridge NSString *)kCVPixelBufferIOSurfacePropertiesKey: @{}
        };
        VTDecompressionSessionRef session = nullptr;
        if (VTDecompressionSessionCreate(kCFAllocatorDefault, format,
                (__bridge CFDictionaryRef)spec, (__bridge CFDictionaryRef)attrs,
                nullptr, &session) != noErr) return nullptr;

        CFTypeRef actual = nullptr;
        const OSStatus status = VTSessionCopyProperty(session,
            kVTDecompressionPropertyKey_UsingHardwareAcceleratedVideoDecoder,
            kCFAllocatorDefault, &actual);
        const bool verified = status == noErr && actual && CFEqual(actual, kCFBooleanTrue);
        if (actual) CFRelease(actual);
        if (verified) return session;
        VTDecompressionSessionInvalidate(session);
        CFRelease(session);
    }
    return nullptr;
}

} // namespace

// This is the source-frame context retained by VT's per-submission output block.
// It carries exactly one Swift token closure and never owns a pixel or texture.
@interface LRAsyncFrameContext : NSObject
@property(nonatomic, copy) LRFrameCompletion completion;
@property(nonatomic) uint64_t ordinal;
@property(nonatomic) uint64_t auSeq;
@property(nonatomic) BOOL presented;
@property(nonatomic) BOOL completed;
@end

@implementation LRAsyncFrameContext
@end

// A separate GPU lease lets completion retire storage even if presentation is
// delayed or missing. No CPU mapping, pixel-buffer lock or texture upload.
@interface LRMetalLease : NSObject {
@public
    CVPixelBufferRef image;
    CVMetalTextureRef luma;
    CVMetalTextureRef chroma;
}
- (void)retire;
@end

@implementation LRMetalLease
- (void)retire {
    if (chroma) { CFRelease(chroma); chroma = nullptr; }
    if (luma) { CFRelease(luma); luma = nullptr; }
    if (image) { CVPixelBufferRelease(image); image = nullptr; }
}
- (void)dealloc {
    [self retire];
}
@end

typedef NS_ENUM(NSInteger, LRFrameEvent) {
    LRFrameFailed, LRFramePresented, LRFrameCompleted, LRFrameSuperseded
};

// No renderer is shared between generations. The frame set is the only lock
// domain. It is never held around callbacks, nextDrawable, VT or GPU waits.
@interface LRRenderGeneration : NSObject
- (instancetype)initWithLayer:(CAMetalLayer *)layer layout:(VideoLayout)layout;
- (BOOL)isOpen;
- (void)fence;
- (void)drain;
- (LRAsyncFrameContext *)admit:(LRFrameCompletion)completion;
- (void)record:(LRFrameEvent)event frame:(LRAsyncFrameContext *)frame;
- (void)enqueue:(CVPixelBufferRef)image frame:(LRAsyncFrameContext *)frame;
@end

@implementation LRRenderGeneration {
    std::atomic<bool> _closed;
    __weak CAMetalLayer *_layer;
    VideoLayout _layout;
    id<MTLCommandQueue> _commands;
    id<MTLRenderPipelineState> _pipeline;
    CVMetalTextureCacheRef _cache;
    dispatch_queue_t _render;
    dispatch_group_t _gpu;
    NSMutableSet<LRAsyncFrameContext *> *_pending;
    uint64_t _nextOrdinal;
    uint64_t _lastCommitted;
    uint64_t _lastPresented;
}

- (instancetype)initWithLayer:(CAMetalLayer *)layer layout:(VideoLayout)layout {
    if (!(self = [super init])) return nil;
    _closed.store(false);
    _layer = layer;
    _layout = layout;
    _render = dispatch_queue_create("landremote.video.render", DISPATCH_QUEUE_SERIAL);
    _gpu = dispatch_group_create();
    _pending = [NSMutableSet setWithCapacity:4];

    id<MTLDevice> device = layer.device;
    if (!device || layer.pixelFormat != MTLPixelFormatBGRA8Unorm_sRGB) return nil;
    _commands = [device newCommandQueue];
    id<MTLLibrary> library = [device newDefaultLibrary];
    MTLRenderPipelineDescriptor *descriptor = [MTLRenderPipelineDescriptor new];
    descriptor.vertexFunction = [library newFunctionWithName:@"lrVideoVertex"];
    descriptor.fragmentFunction = [library newFunctionWithName:@"lrYUV709"];
    descriptor.colorAttachments[0].pixelFormat = layer.pixelFormat;
    if (!_commands || !descriptor.vertexFunction || !descriptor.fragmentFunction) return nil;
    _pipeline = [device newRenderPipelineStateWithDescriptor:descriptor error:nullptr];
    if (!_pipeline || CVMetalTextureCacheCreate(kCFAllocatorDefault, nullptr, device,
            nullptr, &_cache) != kCVReturnSuccess) return nil;
    return self;
}

- (BOOL)isOpen { return !_closed.load(); }
- (void)fence { _closed.store(true); }

- (LRAsyncFrameContext *)admit:(LRFrameCompletion)completion {
    LRAsyncFrameContext *frame = [LRAsyncFrameContext new];
    frame.completion = completion;
    @synchronized (_pending) {
        if (![self isOpen] || _pending.count >= 4 || _nextOrdinal == UINT64_MAX) return nil;
        frame.ordinal = ++_nextOrdinal;
        [_pending addObject:frame];
    }
    return frame;
}

- (void)record:(LRFrameEvent)event frame:(LRAsyncFrameContext *)frame {
    LRFrameCompletion finish;
    LRFrameResult result = LRFrameResultFailed;
    @synchronized (_pending) {
        if (![_pending containsObject:frame]) return;
        if (event == LRFramePresented) {
            frame.presented = YES;
            _lastPresented = std::max(_lastPresented, frame.ordinal);
        }
        if (event == LRFrameCompleted) frame.completed = YES;
        if (event == LRFrameSuperseded) {
            result = LRFrameResultSuperseded;
        } else if (event != LRFrameFailed && [self isOpen]) {
            if (!frame.presented || !frame.completed) return;
            // A newer drawable may have appeared while this one waited for
            // its command buffer completion handler.
            result = frame.ordinal == _lastPresented ? LRFrameResultShown : LRFrameResultSuperseded;
        }
        finish = frame.completion;
        frame.completion = nil;
        [_pending removeObject:frame];
    }
    if (![self isOpen]) result = LRFrameResultSuperseded;
    const bool shown = result == LRFrameResultShown;
    finish(result, frame.auSeq, shown ? uint32_t(_layout.visible.size.width) : 0,
                   shown ? uint32_t(_layout.visible.size.height) : 0);
}

- (BOOL)encode:(LRMetalLease *)lease frame:(LRAsyncFrameContext *)frame {
    if (![self isOpen]) return NO;
    simd_float4 aperture;
    CVPixelBufferRef image = lease->image;
    if (!_layout.checkImage(image, aperture)) return NO;
    const size_t w = CVPixelBufferGetWidth(image), h = CVPixelBufferGetHeight(image);
    if (CVMetalTextureCacheCreateTextureFromImage(kCFAllocatorDefault, _cache, image, nullptr,
            MTLPixelFormatR8Unorm, w, h, 0, &lease->luma) != kCVReturnSuccess ||
        CVMetalTextureCacheCreateTextureFromImage(kCFAllocatorDefault, _cache, image, nullptr,
            MTLPixelFormatRG8Unorm, w / 2, h / 2, 1, &lease->chroma) != kCVReturnSuccess)
        return NO;
    id<MTLTexture> y = CVMetalTextureGetTexture(lease->luma);
    id<MTLTexture> uv = CVMetalTextureGetTexture(lease->chroma);
    if (!y || !uv || ![self isOpen]) return NO;

    id<CAMetalDrawable> drawable = [_layer nextDrawable];
    if (!drawable || !drawable.texture.width || !drawable.texture.height ||
        drawable.texture.pixelFormat != MTLPixelFormatBGRA8Unorm_sRGB || ![self isOpen])
        return NO;
    const CGSize drawableSize = _layer.drawableSize;
    if (drawable.texture.width != drawableSize.width || drawable.texture.height != drawableSize.height)
        return NO;
    MTLRenderPassDescriptor *pass = [MTLRenderPassDescriptor renderPassDescriptor];
    pass.colorAttachments[0].texture = drawable.texture;
    pass.colorAttachments[0].loadAction = MTLLoadActionClear;
    pass.colorAttachments[0].clearColor = MTLClearColorMake(0, 0, 0, 1);
    pass.colorAttachments[0].storeAction = MTLStoreActionStore;
    id<MTLCommandBuffer> buffer = [_commands commandBuffer];
    id<MTLRenderCommandEncoder> encoder = [buffer renderCommandEncoderWithDescriptor:pass];
    if (!encoder) return NO;
    const uint32_t fullRange = _layout.full;
    [encoder setViewport:_layout.fit(drawable.texture)];
    [encoder setRenderPipelineState:_pipeline];
    [encoder setFragmentTexture:y atIndex:0];
    [encoder setFragmentTexture:uv atIndex:1];
    [encoder setFragmentBytes:&aperture length:sizeof(aperture) atIndex:0];
    [encoder setFragmentBytes:&fullRange length:sizeof(fullRange) atIndex:1];
    [encoder drawPrimitives:MTLPrimitiveTypeTriangle vertexStart:0 vertexCount:3];
    [encoder endEncoding];
    if (![self isOpen]) return NO;

    __weak LRRenderGeneration *generation = self;
#if TARGET_OS_SIMULATOR
    [generation record:LRFrameFailed frame:frame];
#else
    [drawable addPresentedHandler:^(id<MTLDrawable> displayed) {
        [generation record:displayed.presentedTime > 0 ? LRFramePresented : LRFrameFailed
                     frame:frame];
    }];
#endif
    dispatch_group_t gpu = _gpu;
    dispatch_group_enter(gpu);
    [buffer addCompletedHandler:^(id<MTLCommandBuffer> finished) {
        const BOOL ok = finished.status == MTLCommandBufferStatusCompleted && !finished.error;
        [lease retire];
        dispatch_group_leave(gpu);
        [generation record:ok ? LRFrameCompleted : LRFrameFailed frame:frame];
    }];
    _lastCommitted = frame.ordinal;
    [buffer presentDrawable:drawable];
    [buffer commit];
    return YES;
}

- (void)enqueue:(CVPixelBufferRef)image frame:(LRAsyncFrameContext *)frame {
    LRMetalLease *lease = [LRMetalLease new];
    lease->image = CVPixelBufferRetain(image);
    dispatch_async(_render, ^{
        @autoreleasepool {
            // A later AU may have reached this serial queue first. Retire the
            // old ticket without displaying it or interrupting the new chain.
            if (frame.ordinal <= self->_lastCommitted) {
                [self record:LRFrameSuperseded frame:frame];
            } else if (![self encode:lease frame:frame]) {
                [self record:LRFrameFailed frame:frame];
            }
        }
    });
}

- (void)drain {
    // The caller has already fenced and waited for the last VT output handler.
    dispatch_sync(_render, ^{});
    dispatch_group_wait(_gpu, DISPATCH_TIME_FOREVER);
    NSArray<LRAsyncFrameContext *> *remaining;
    @synchronized (_pending) { remaining = _pending.allObjects; }
    for (LRAsyncFrameContext *frame in remaining) [self record:LRFrameFailed frame:frame];
    if (_cache) {
        CVMetalTextureCacheFlush(_cache, 0);
        CFRelease(_cache);
        _cache = nullptr;
    }
}
@end

static void drainGeneration(VTDecompressionSessionRef session, CMVideoFormatDescriptionRef format,
                            LRRenderGeneration *renderer) {
    [renderer fence];
    if (session) {
        VTDecompressionSessionWaitForAsynchronousFrames(session);
        VTDecompressionSessionInvalidate(session);
        CFRelease(session);
    }
    [renderer drain];
    if (format) CFRelease(format);
}

@implementation LRVideoDecoderBridge {
    LRRenderGeneration *_renderer;
    CMVideoFormatDescriptionRef _format;
    VTDecompressionSessionRef _session;
    VideoLayout _layout;
    uint32_t _maxAU;
    BOOL _drained;
}

+ (BOOL)probeWidth:(uint32_t)width codedHeight:(uint32_t)height fps:(uint32_t)fps {
    // Progressive High 5.2, 4:2:0, one reference, POC type 2. The VUI
    // specifies one tick and time_scale = 2*fps. A bottom crop of four
    // chroma rows removes eight luma rows from the 1088-line fixture.
    struct Fixture {
        uint32_t width, height, fps;
        std::vector<uint8_t> sps;
    };
    static const Fixture trials[] = {
        {3840, 2160, 60, {0x67, 0x64, 0x00, 0x34, 0xac, 0xb4, 0x01, 0xe0, 0x02, 0x1f, 0x42, 0x00, 0x00, 0x03, 0x00, 0x02, 0x00, 0x00, 0x03, 0x00, 0xf1, 0x08}},
        {3840, 2160, 30, {0x67, 0x64, 0x00, 0x34, 0xac, 0xb4, 0x01, 0xe0, 0x02, 0x1f, 0x42, 0x00, 0x00, 0x03, 0x00, 0x02, 0x00, 0x00, 0x03, 0x00, 0x79, 0x08}},
        {2560, 1600, 60, {0x67, 0x64, 0x00, 0x34, 0xac, 0xb4, 0x01, 0x40, 0x06, 0x4d, 0x08, 0x00, 0x00, 0x03, 0x00, 0x08, 0x00, 0x00, 0x03, 0x03, 0xc4, 0x20}},
        {2560, 1600, 30, {0x67, 0x64, 0x00, 0x34, 0xac, 0xb4, 0x01, 0x40, 0x06, 0x4d, 0x08, 0x00, 0x00, 0x03, 0x00, 0x08, 0x00, 0x00, 0x03, 0x01, 0xe4, 0x20}},
        {2560, 1440, 60, {0x67, 0x64, 0x00, 0x34, 0xac, 0xb4, 0x01, 0x40, 0x05, 0xad, 0x08, 0x00, 0x00, 0x03, 0x00, 0x08, 0x00, 0x00, 0x03, 0x03, 0xc4, 0x20}},
        {2560, 1440, 30, {0x67, 0x64, 0x00, 0x34, 0xac, 0xb4, 0x01, 0x40, 0x05, 0xad, 0x08, 0x00, 0x00, 0x03, 0x00, 0x08, 0x00, 0x00, 0x03, 0x01, 0xe4, 0x20}},
        {1920, 1088, 60, {0x67, 0x64, 0x00, 0x34, 0xac, 0xb4, 0x03, 0xc0, 0x11, 0x3f, 0x2c, 0x20, 0x00, 0x00, 0x03, 0x00, 0x20, 0x00, 0x00, 0x0f, 0x10, 0x80}},
        {1920, 1088, 30, {0x67, 0x64, 0x00, 0x34, 0xac, 0xb4, 0x03, 0xc0, 0x11, 0x3f, 0x2c, 0x20, 0x00, 0x00, 0x03, 0x00, 0x20, 0x00, 0x00, 0x07, 0x90, 0x80}},
        {1280, 720, 60, {0x67, 0x64, 0x00, 0x34, 0xac, 0xb4, 0x02, 0x80, 0x2d, 0xd0, 0x80, 0x00, 0x00, 0x03, 0x00, 0x80, 0x00, 0x00, 0x3c, 0x42}},
        {1280, 720, 30, {0x67, 0x64, 0x00, 0x34, 0xac, 0xb4, 0x02, 0x80, 0x2d, 0xd0, 0x80, 0x00, 0x00, 0x03, 0x00, 0x80, 0x00, 0x00, 0x1e, 0x42}},
    };
    static const uint8_t pps[] = {0x68, 0xce, 0x3c, 0x80};
#if TARGET_OS_SIMULATOR
    return NO;
#endif
    if (!VTIsHardwareDecodeSupported(kCMVideoCodecType_H264)) return NO;
    id<MTLDevice> device = MTLCreateSystemDefaultDevice();
    if (!device) return NO;
    for (const auto &trial : trials) {
        if (width != trial.width || height != trial.height || fps != trial.fps) continue;
        const uint8_t *sets[] = {trial.sps.data(), pps};
        const size_t lengths[] = {trial.sps.size(), sizeof(pps)};
        const uint32_t visibleHeight = height == 1088 ? 1080 : height;
        const VideoLayout test = {CGSizeMake(width, height), CGRectMake(0, 0, width, visibleHeight), false};
        auto format = makeFormat(sets, lengths, test);
        if (!format) return NO;
        auto session = makeHardwareSession(format, test);
        // Test an actual NV12 IOSurface and both Metal plane views. Actual
        // decoder output is independently checked on every frame.
        CVPixelBufferRef pixel = nullptr;
        CVMetalTextureCacheRef cache = nullptr;
        CVMetalTextureRef y = nullptr, uv = nullptr;
        NSDictionary *attrs = @{
            (__bridge NSString *)kCVPixelBufferMetalCompatibilityKey: @YES,
            (__bridge NSString *)kCVPixelBufferIOSurfacePropertiesKey: @{}
        };
        simd_float4 crop;
        const bool ok = session &&
            CVPixelBufferCreate(nullptr, width, visibleHeight, test.pixelFormat(),
                                (__bridge CFDictionaryRef)attrs, &pixel) == kCVReturnSuccess &&
            test.checkImage(pixel, crop) &&
            CVMetalTextureCacheCreate(nullptr, nullptr, device, nullptr, &cache) == kCVReturnSuccess &&
            CVMetalTextureCacheCreateTextureFromImage(nullptr, cache, pixel, nullptr, MTLPixelFormatR8Unorm,
                width, visibleHeight, 0, &y) == kCVReturnSuccess && y && CVMetalTextureGetTexture(y) &&
            CVMetalTextureCacheCreateTextureFromImage(nullptr, cache, pixel, nullptr, MTLPixelFormatRG8Unorm,
                width / 2, visibleHeight / 2, 1, &uv) == kCVReturnSuccess && uv && CVMetalTextureGetTexture(uv);
        if (uv) CFRelease(uv);
        if (y) CFRelease(y);
        if (cache) CFRelease(cache);
        if (pixel) CFRelease(pixel);
        drainGeneration(session, format, nil);
        return ok;
    }
    return NO;
}

- (instancetype)initWithLayer:(CAMetalLayer *)layer
                    codedSize:(CGSize)codedSize
                  visibleRect:(CGRect)visibleRect
                    fullRange:(BOOL)fullRange
                        maxAU:(uint32_t)maxAU {
    if (!(self = [super init])) return nil;
    _layout = {codedSize, visibleRect, bool(fullRange)};
    _maxAU = maxAU;
    if (!_layout.valid() || !maxAU || maxAU > (4u << 20)) return nil;
    if (@available(iOS 17.0, *)) {
        _renderer = [[LRRenderGeneration alloc] initWithLayer:layer layout:_layout];
        return _renderer ? self : nil;
    }
    return nil;
}

- (BOOL)submit:(NSData *)annexB idr:(BOOL)idr auSeq:(uint64_t)auSeq completion:(LRFrameCompletion)completion {
    LRRenderGeneration *generation = _renderer;
    if (!auSeq || ![generation isOpen] || !completion || annexB.length < 5 || annexB.length > _maxAU)
        return NO;
    AccessUnit au;
    if (!inspect(annexB, idr, au)) return NO;
    if (au.hasIDR) {
        auto format = makeFormat(au.sets, au.lengths, _layout);
        if (!format) return NO;
        if (_format) {
            // A parameter-set change must arrive with a new M1 config/generation.
            const bool same = CMFormatDescriptionEqual(_format, format);
            CFRelease(format);
            if (!same) return NO;
        } else {
            _format = format;
            _session = makeHardwareSession(format, _layout);
        }
    }
    if (!_session || ![generation isOpen]) return NO;
    auto sample = makeSample(annexB, au, _format);
    if (!sample) return NO;
    LRAsyncFrameContext *frame = [generation admit:completion];
    if (!frame) {
        CFRelease(sample);
        return NO;
    }

    frame.auSeq = auSeq;
    // Unlike an unretained sourceFrameRefCon, each output block keeps its own
    // context alive through out-of-order, synchronous or delayed VT callbacks.
    VTDecodeInfoFlags flags = {};
    OSStatus result = VTDecompressionSessionDecodeFrameWithOutputHandler(
        _session, sample, kVTDecodeFrame_EnableAsynchronousDecompression, &flags,
        ^(OSStatus status, VTDecodeInfoFlags info, CVImageBufferRef image, CMTime, CMTime) {
            @autoreleasepool {
                if (status != noErr || (info & kVTDecodeInfo_FrameDropped) || !image ||
                    ![generation isOpen]) {
                    [generation record:LRFrameFailed frame:frame];
                    return;
                }
                [generation enqueue:image frame:frame];
            }
        });
    CFRelease(sample);
    if (result != noErr || (flags & kVTDecodeInfo_FrameDropped))
        [generation record:LRFrameFailed frame:frame];
    return YES;
}

- (void)fence {
    [_renderer fence];
}

- (void)drain {
    if (_drained) return;
    _drained = YES;
    drainGeneration(_session, _format, _renderer);
    _session = nullptr;
    _format = nullptr;
}

- (void)dealloc {
    if (!_drained && _renderer) {
        // Fallback if the owner disappeared without scheduling an explicit drain.
        // Never run a blocking wait on the thread dropping the last reference.
        LRRenderGeneration *renderer = _renderer;
        [renderer fence];
        auto session = _session;
        auto format = _format;
        dispatch_async(dispatch_get_global_queue(QOS_CLASS_UTILITY, 0), ^{
            drainGeneration(session, format, renderer);
        });
    }
}
@end

#import <Foundation/Foundation.h>
#import <QuartzCore/CAMetalLayer.h>

NS_ASSUME_NONNULL_BEGIN

typedef NS_ENUM(NSInteger, LRFrameResult) {
    LRFrameResultFailed,
    LRFrameResultSuperseded,
    LRFrameResultShown
};

/// Bind the Swift frame token in this closure. Completion may arrive on any queue.
typedef void (^LRFrameCompletion)(LRFrameResult result, uint64_t auSeq, uint32_t visibleWidth, uint32_t visibleHeight);

/// One instance per decoder/surface/render generation. Use a serial worker for
/// initialization, submit and drain. The layer must cover the safe area only.
@interface LRVideoDecoderBridge : NSObject

+ (BOOL)probeWidth:(uint32_t)width codedHeight:(uint32_t)height fps:(uint32_t)fps
    NS_SWIFT_NAME(probe(width:codedHeight:fps:));
- (instancetype)init NS_UNAVAILABLE;
- (nullable instancetype)initWithLayer:(CAMetalLayer *)layer
                            codedSize:(CGSize)codedSize
                          visibleRect:(CGRect)visibleRect
                            fullRange:(BOOL)fullRange
                                maxAU:(uint32_t)maxAU
    NS_SWIFT_NAME(init(layer:codedSize:visibleRect:fullRange:maxAU:));

/// NO rejects synchronously without a callback. YES guarantees one terminal
/// callback, including on cancellation. Only LRFrameResultShown proves presentation.
- (BOOL)submit:(NSData *)annexB
           idr:(BOOL)idr
         auSeq:(uint64_t)auSeq
    completion:(LRFrameCompletion)completion
    NS_SWIFT_NAME(submit(_:idr:auSeq:completion:));

/// Any thread. Irreversible. Does not wait for VT, a drawable or the GPU.
- (void)fence;
/// Never call from a callback or the UI thread. Safe to repeat.
- (void)drain;
@end

NS_ASSUME_NONNULL_END

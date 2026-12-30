#include "ayuv_avx2.h"

#if defined(_M_IX86) || defined(_M_X64)
#include <intrin.h>
#elif defined(__i386__) || defined(__x86_64__)
#include <cpuid.h>
#endif

namespace landremote::decoder {
#if defined(_M_IX86) || defined(_M_X64) || defined(__i386__) || defined(__x86_64__)
// Keep this entry private to the dispatcher. This file must be built for
// the baseline ISA, including when the executable is linked with LTO.
void convertAyuvAvx2(const AyuvReadView &, uint8_t *, const AyuvCoefficients &);

static bool checkAvx2()
{
    constexpr unsigned avxAndOsxsave = (1u << 28) | (1u << 27);
#ifdef _MSC_VER
    int regs[4]{};
    __cpuid(regs, 0);
    if (regs[0] < 7) return false;
    __cpuid(regs, 1);
    if ((regs[2] & avxAndOsxsave) != avxAndOsxsave || (_xgetbv(0) & 6) != 6) return false;
    __cpuidex(regs, 7, 0);
    return (regs[1] & (1u << 5)) != 0;
#else
    unsigned a, b, c, d;
    if (!__get_cpuid(1, &a, &b, &c, &d) || (c & avxAndOsxsave) != avxAndOsxsave) return false;
    // XGETBV is legal only after OSXSAVE. Require both XMM and YMM state.
    __asm__ volatile ("xgetbv" : "=a"(a), "=d"(d) : "c"(0));
    return (a & 6) == 6 && __get_cpuid_count(7, 0, &a, &b, &c, &d) && (b & bit_AVX2);
#endif
}
#endif

bool ayuvAvx2Available()
{
#if defined(_M_IX86) || defined(_M_X64) || defined(__i386__) || defined(__x86_64__)
    static const bool available = checkAvx2();
    return available;
#else
    return false;
#endif
}

void convertAyuvDispatched(const AyuvReadView &view, uint8_t *rgba)
{
#if defined(_M_IX86) || defined(_M_X64) || defined(__i386__) || defined(__x86_64__)
    if (ayuvAvx2Available())
        return convertAyuvAvx2(view, rgba, ayuvCoefficients(view.matrix, view.range));
#endif
    convertAyuvScalar(view, rgba);
}
} // namespace landremote::decoder

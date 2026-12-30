#pragma once
#include "ayuv_contract.h"

namespace landremote::decoder {
// CPU + OS capability only. Product enablement is decided by the backend.
bool ayuvAvx2Available();
void convertAyuvDispatched(const AyuvReadView &view, uint8_t *rgba);
}

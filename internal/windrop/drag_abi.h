#pragma once
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

typedef struct LRDragRequestV1 {
    uint32_t size;
    uint32_t flags;
    uint64_t operation;
    int32_t x;
    int32_t y;
    uint32_t target_pid;
    uint32_t reserved;
    uintptr_t target_hwnd;
    uintptr_t data_object;
    uint64_t callback_id;
} LRDragRequestV1;

typedef struct LRDragResultV1 {
    uint32_t size;
    int32_t hr;
    uint32_t effect;
    uint32_t state;
    uint64_t operation;
    uint32_t reason;
    uint32_t reserved;
} LRDragResultV1;

int32_t lr_do_drag_drop_v1(const LRDragRequestV1 *request, LRDragResultV1 *result);

// All remaining types are private to the agent. No pointer or handle in
// either struct may cross a process or wire boundary.
typedef struct LRLocalTarget {
    uintptr_t window, root, hit, process;
    uint64_t creation;
    uint32_t pid;
    int32_t x, y;
} LRLocalTarget;

int lr_pin_target(int32_t x, int32_t y, LRLocalTarget *target);
int lr_check_target(const LRLocalTarget *target);
int lr_source_card(int32_t x, int32_t y, uint64_t callback_id);
int lr_pump_drag(void);

#ifdef __cplusplus
}
#endif

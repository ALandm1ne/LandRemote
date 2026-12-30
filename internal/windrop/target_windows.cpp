//go:build windows && amd64 && cgo

#include <windows.h>
#include "drag_abi.h"

namespace {
struct Handle {
    HANDLE value = nullptr;
    ~Handle() { if (value) CloseHandle(value); }
};

bool named(HANDLE object, const wchar_t *name) {
    WCHAR buf[64]{};
    DWORD needed = 0;
    return object && GetUserObjectInformationW(object, UOI_NAME, buf, sizeof(buf), &needed) &&
           lstrcmpiW(buf, name) == 0;
}

bool ordinaryDesktop() {
    if (!named(GetProcessWindowStation(), L"WinSta0") ||
        !named(GetThreadDesktop(GetCurrentThreadId()), L"Default")) return false;
    HDESK input = OpenInputDesktop(0, FALSE, DESKTOP_READOBJECTS);
    if (!input) return false;
    bool ok = named(input, L"Default");
    CloseDesktop(input);
    return ok;
}

DWORD pid(HWND h) {
    DWORD process = 0;
    return h && GetWindowThreadProcessId(h, &process) ? process : 0;
}

bool checkProcess(HANDLE target, LRLocalTarget &id) {
    if (WaitForSingleObject(target,0) != WAIT_TIMEOUT || GetProcessId(target) != id.pid) return false;
    FILETIME created{}, exited{}, kernel{}, user{};
    if (!GetProcessTimes(target,&created,&exited,&kernel,&user)) return false;
    id.creation = (uint64_t(created.dwHighDateTime)<<32) | created.dwLowDateTime;
    return id.creation != 0;
}

bool inspect(LRLocalTarget &id) {
    if (!ordinaryDesktop()) return false;
    HWND hit = WindowFromPhysicalPoint({id.x,id.y});
    HWND root = hit ? GetAncestor(hit, GA_ROOT) : nullptr;
    DWORD process = pid(hit);
    if (!process || process == GetCurrentProcessId() || pid(root) != process ||
        !IsWindowVisible(hit) || !IsWindowEnabled(hit)) return false;
    // Registration is only a hint. Never dereference a foreign window property.
    HWND candidate = nullptr;
    HWND h=hit;
    for (int depth=0; h && depth<64; depth++,h=GetAncestor(h,GA_PARENT)) {
        if (pid(h)!=process || !IsWindowVisible(h) || !IsWindowEnabled(h)) return false;
        if (!candidate && GetPropW(h,L"OleDropTargetInterface")) candidate=h;
        if (h==root) break;
    }
    if (!candidate || h!=root) return false;
    id.pid=process;
    id.hit=reinterpret_cast<uintptr_t>(hit);
    id.window=reinterpret_cast<uintptr_t>(candidate);
    id.root=reinterpret_cast<uintptr_t>(root);
    return true;
}
}

extern "C" int lr_check_target(const LRLocalTarget *id) {
    if (!id || !id->process) return 0;
    LRLocalTarget current{};
    current.x=id->x;
    current.y=id->y;
    current.pid=id->pid;
    return checkProcess(reinterpret_cast<HANDLE>(id->process),current) &&
        current.creation==id->creation &&
        inspect(current) && current.pid==id->pid && current.hit==id->hit &&
        current.window==id->window && current.root==id->root;
}

extern "C" int lr_pin_target(int32_t x,int32_t y,LRLocalTarget *out) {
    if (!out) return 0;
    LRLocalTarget id{};
    id.x=x;
    id.y=y;
    if (!inspect(id)) return 0;
    Handle p{OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION | SYNCHRONIZE, FALSE, id.pid)};
    id.process=reinterpret_cast<uintptr_t>(p.value);
    if (!p.value || !checkProcess(p.value,id) || !lr_check_target(&id)) return 0;
    *out=id;
    p.value=nullptr;
    return 1;
}

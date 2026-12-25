//go:build windows && cgo

#include <windows.h>
#include <exdisp.h>
#include <shlobj.h>
#include <shlguid.h>
#include <stdint.h>

// This window property is an implementation detail, and can be missing or
// spoofed. Never dereference it, marshal it, or call DragEnter to probe a target.
extern "C" int landremote_ole_drop_hint(uintptr_t hwnd) {
    HWND window = reinterpret_cast<HWND>(hwnd);
    return window && IsWindowVisible(window) && IsWindowEnabled(window) &&
           GetPropW(window, L"OleDropTargetInterface") != nullptr;
}

template<class T> struct ComPtr {
    T* p = nullptr;
    ~ComPtr() { if (p) p->Release(); }
    T* operator->() const { return p; }
};

static bool lookup(HWND root, HWND hit, wchar_t* path) {
    ComPtr<IShellWindows> shells;
    if (FAILED(CoCreateInstance(CLSID_ShellWindows, nullptr, CLSCTX_LOCAL_SERVER,
                                IID_PPV_ARGS(&shells.p)))) return false;
    long count = 0;
    bool found = false;
    bool ambiguous = false;
    if (FAILED(shells->get_Count(&count))) return false;
    for (long i = 0; i < count; ++i) {
        VARIANT index{};
        index.vt = VT_I4;
        index.lVal = i;
        ComPtr<IDispatch> disp;
        ComPtr<IWebBrowserApp> app;
        SHANDLE_PTR hwnd = 0;
        if (FAILED(shells->Item(index, &disp.p)) || !disp.p ||
            FAILED(disp->QueryInterface(IID_PPV_ARGS(&app.p))) ||
            FAILED(app->get_HWND(&hwnd)) || reinterpret_cast<HWND>(hwnd) != root) continue;
        ComPtr<IServiceProvider> services;
        ComPtr<IShellBrowser> browser;
        ComPtr<IShellView> view;
        ComPtr<IFolderView> folderView;
        ComPtr<IPersistFolder2> folder;
        HWND viewWindow = nullptr;
        if (FAILED(disp->QueryInterface(IID_PPV_ARGS(&services.p))) ||
            FAILED(services->QueryService(SID_STopLevelBrowser, IID_PPV_ARGS(&browser.p))) ||
            FAILED(browser->QueryActiveShellView(&view.p)) ||
            FAILED(view->GetWindow(&viewWindow)) || !IsWindowVisible(viewWindow) ||
            GetAncestor(viewWindow, GA_ROOT) != root ||
            FAILED(view->QueryInterface(IID_PPV_ARGS(&folderView.p))) ||
            FAILED(folderView->GetFolder(IID_PPV_ARGS(&folder.p)))) continue;
        PIDLIST_ABSOLUTE pidl = nullptr;
        if (FAILED(folder->GetCurFolder(&pidl)) || !pidl) continue;
        wchar_t candidate[MAX_PATH]{};
        BOOL ok = SHGetPathFromIDListW(pidl, candidate);
        CoTaskMemFree(pidl);
        // Direct hits take precedence. For Explorer chrome, require just one
        // visible filesystem view so a background tab cannot receive the drop.
        if (hit == viewWindow || IsChild(viewWindow, hit)) {
            if (!ok) return false;
            lstrcpynW(path, candidate, MAX_PATH);
            return true;
        }
        if (!ok || (found && lstrcmpiW(path, candidate))) ambiguous = true;
        if (ok) {
            lstrcpynW(path, candidate, MAX_PATH);
            found = true;
        }
    }
    return found && !ambiguous;
}
extern "C" int landremote_explorer_folder(uintptr_t root, uintptr_t hit, uint16_t* path) {
    if (FAILED(CoInitializeEx(nullptr, COINIT_APARTMENTTHREADED))) return 0;
    bool ok = lookup(reinterpret_cast<HWND>(root), reinterpret_cast<HWND>(hit),
                     reinterpret_cast<wchar_t*>(path));
    CoUninitialize();
    return ok;
}

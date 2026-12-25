package windisplay

import (
	"errors"
	"strings"
)

type renderGPU struct {
	id            AdapterLUID
	vendor, flags uint32
	memory        uint64
	path, name    string
}

// Exclude third-party virtual displays even when DXGI lacks the software flag.
func virtualAdapter(name string) bool {
	id := strings.ToUpper(strings.ReplaceAll(name, "\\", "#"))
	return strings.Contains(id, "ROOT#DISPLAY#") || strings.Contains(id, "GAMEVIEWER") ||
		strings.Contains(id, "SUDOMAKER") || strings.Contains(id, "SUDOVDA")
}

func selectRenderGPU(gpus []renderGPU, active TopologySnapshot) (AdapterLUID, error) {
	excluded := make(map[AdapterLUID]bool)
	for _, p := range active.Paths {
		if p.IsVirtual {
			excluded[p.AdapterLUID] = true
		}
	}
	var best renderGPU
	for _, gpu := range gpus {
		const software = 2 // DXGI_ADAPTER_FLAG_SOFTWARE
		if gpu.id == (AdapterLUID{}) || excluded[gpu.id] || gpu.flags&software != 0 || gpu.vendor == 0x1414 ||
			virtualAdapter(gpu.path) || virtualAdapter(gpu.name) {
			continue
		}
		if best.id == (AdapterLUID{}) || gpu.memory > best.memory {
			best = gpu
		}
	}
	if best.id == (AdapterLUID{}) {
		return AdapterLUID{}, errors.New("no hardware render adapter available for Super Screen")
	}
	return best.id, nil
}

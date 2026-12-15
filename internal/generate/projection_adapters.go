package generate

import (
	"cmp"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
)

// Adapters depend on declarations, not the build-specific identities embedded
// in composition and its descriptor. Keep their pure value cache separate so
// ordinary implementation edits still rebuild those identity-bearing outputs.
var adapterProjections = struct {
	sync.Mutex
	entries map[[32]byte][]applicationAdapter
	bytes   int
}{entries: make(map[[32]byte][]applicationAdapter)}

func cachedApplicationAdapters(input projectionInput, generatedImport string, render func() ([]applicationAdapter, error)) ([]applicationAdapter, error) {
	key, err := input.key("go-application-adapters", generatedImport)
	if err != nil {
		return render()
	}
	adapterProjections.Lock()
	adapters, found := adapterProjections.entries[key]
	if found {
		adapters = cloneApplicationAdapters(adapters)
	}
	adapterProjections.Unlock()
	if found {
		return adapters, nil
	}
	adapters, err = render()
	if err != nil {
		return nil, err
	}
	size := 0
	for _, adapter := range adapters {
		size += len(adapter.Source) + len(adapter.Address) + len(adapter.ContractRevision) + len(adapter.ImportPath) + len(adapter.PackageName) + len(adapter.RelativeDir) + len(adapter.PackageABI) + len(adapter.Implementation) + len(adapter.Contract)
		for _, address := range adapter.Covered {
			size += len(address)
		}
	}
	if size <= projectionCacheLimit {
		adapterProjections.Lock()
		if _, exists := adapterProjections.entries[key]; !exists {
			if adapterProjections.bytes+size > projectionCacheLimit || len(adapterProjections.entries) >= 8 {
				clear(adapterProjections.entries)
				adapterProjections.bytes = 0
			}
			adapterProjections.entries[key] = cloneApplicationAdapters(adapters)
			adapterProjections.bytes += size
		}
		adapterProjections.Unlock()
	}
	return adapters, nil
}

func cloneApplicationAdapters(adapters []applicationAdapter) []applicationAdapter {
	cloned := slices.Clone(adapters)
	for i := range cloned {
		cloned[i].Source = slices.Clone(adapters[i].Source)
		cloned[i].Covered = slices.Clone(adapters[i].Covered)
	}
	return cloned
}

func renderApplicationAdapters(result *Result, idx *resourceIndex, generatedImport string) ([]applicationAdapter, error) {
	adapters, err := projectNativeServices(result, func(module, service Resource) (applicationAdapter, error) {
		return renderApplicationAdapter(result, idx, module, service, generatedImport)
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(adapters, func(a, b applicationAdapter) int {
		return cmp.Compare(a.Address, b.Address)
	})
	return adapters, nil
}

// planApplicationAdapters returns adapter identities without rendering sources,
// so build preparation can list service processes on every rebuild cheaply.
func planApplicationAdapters(result *Result, byAddress map[string]Resource, generatedImport string) ([]applicationAdapterPlan, error) {
	plans, err := projectNativeServices(result, func(module, service Resource) (applicationAdapterPlan, error) {
		return planApplicationAdapter(result, byAddress, module, service, generatedImport)
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(plans, func(a, b applicationAdapterPlan) int {
		return cmp.Compare(a.Address, b.Address)
	})
	return plans, nil
}

// Plan and render independent services concurrently, reporting errors in service order.
func projectNativeServices[T any](result *Result, project func(module, service Resource) (T, error)) ([]T, error) {
	type target struct {
		module  Resource
		service Resource
	}
	var targets []target
	if err := forEachNativeServiceModule(result, func(module, service Resource) error {
		targets = append(targets, target{module: module, service: service})
		return nil
	}); err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return nil, nil
	}
	adapters := make([]T, len(targets))
	errs := make([]error, len(targets))
	workers := min(16, max(4, runtime.GOMAXPROCS(0)), len(targets))
	var next atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for {
				i := int(next.Add(1)) - 1
				if i >= len(targets) {
					return
				}
				adapters[i], errs[i] = project(targets[i].module, targets[i].service)
			}
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return adapters, nil
}

func forEachNativeServiceModule(result *Result, visit func(module, service Resource) error) error {
	modules := map[string]Resource{}
	for _, module := range localModuleInstances(result.Manifest.Resources) {
		modules[moduleInstancePath(module)] = module
	}
	for _, service := range goRuntimeServices(result.Manifest.Resources) {
		module, ok := modules[service.Module]
		if !ok {
			return fmt.Errorf("native service %s is not owned by a local module", service.Address)
		}
		if err := visit(module, service); err != nil {
			return err
		}
	}
	return nil
}

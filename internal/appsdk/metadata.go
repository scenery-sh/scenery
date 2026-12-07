package appsdk

import (
	"strings"
	"sync"

	"scenery.sh/internal/envpolicy"
	"scenery.sh/runtime/shared"
)

var metadata = struct {
	sync.RWMutex
	value shared.AppMetadata
}{value: shared.AppMetadata{Environment: defaultEnvironment()}}

func SetMetadata(value shared.AppMetadata) {
	metadata.Lock()
	metadata.value = value
	metadata.Unlock()
}

func SetPublicBaseURL(value string) {
	metadata.Lock()
	metadata.value.APIBaseURL = value
	metadata.Unlock()
}

func Metadata() *shared.AppMetadata {
	metadata.RLock()
	value := metadata.value
	metadata.RUnlock()
	return &value
}

func DefaultEnvironment() shared.Environment {
	return defaultEnvironment()
}

func defaultEnvironment() shared.Environment {
	mode := strings.ToLower(strings.TrimSpace(envpolicy.Get("SCENERY_RUNTIME_MODE")))
	name := strings.TrimSpace(envpolicy.Get("SCENERY_RUNTIME_ENV"))
	cloud := strings.ToLower(strings.TrimSpace(envpolicy.Get("SCENERY_CLOUD")))

	if mode == "production" || (mode == "" && strings.EqualFold(name, "production")) {
		envName := name
		if envName == "" {
			envName = "production"
		}
		cloudProvider := shared.CloudProduction
		if cloud != "" && cloud != string(shared.CloudLocal) {
			cloudProvider = shared.CloudProvider(cloud)
		}
		return shared.Environment{Name: envName, Type: shared.EnvProduction, Cloud: cloudProvider}
	}
	if mode == "test" || strings.EqualFold(name, "test") {
		envName := name
		if envName == "" {
			envName = "test"
		}
		return shared.Environment{Name: envName, Type: shared.EnvTest, Cloud: shared.CloudLocal}
	}
	envName := name
	if envName == "" {
		envName = "local"
	}
	return shared.Environment{Name: envName, Type: shared.EnvDevelopment, Cloud: shared.CloudLocal}
}

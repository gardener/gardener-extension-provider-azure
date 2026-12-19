package features

import (
	"k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/component-base/featuregate"
)

const (
	// DisableRemedyController is deprecated and ignored. The remedy-controller is not deployed anymore, and its leftovers
	// are always cleaned up. It is only kept so that existing configurations remain valid.
	// alpha: v1.29.0
	// deprecated: v1.67.0
	// TODO(kon-angelo): Remove this feature gate together with the remedy-controller cleanup in v1.70.0.
	DisableRemedyController featuregate.Feature = "DisableRemedyController"
	// EnableImmutableBuckets controls whether the controller would react to immutable bucket configuration. Extra permissions from Azure are necessary for this feature to work.
	// alpha: v1.52.0
	EnableImmutableBuckets featuregate.Feature = "EnableImmutableBuckets"
)

// ExtensionFeatureGate is the feature gate for the extension controllers.
var ExtensionFeatureGate = featuregate.NewFeatureGate()

func init() {
	RegisterExtensionFeatureGate()
}

// RegisterExtensionFeatureGate registers features to the extension feature gate.
func RegisterExtensionFeatureGate() {
	runtime.Must(ExtensionFeatureGate.Add(map[featuregate.Feature]featuregate.FeatureSpec{
		DisableRemedyController: {Default: true, PreRelease: featuregate.Deprecated},
	}))
	runtime.Must(ExtensionFeatureGate.Add(map[featuregate.Feature]featuregate.FeatureSpec{
		EnableImmutableBuckets: {Default: false, PreRelease: featuregate.Alpha},
	}))
}

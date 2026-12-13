package peer

import (
	"os"
	"strings"
)

// virtualInterfacePrefixes lists common container/virtual bridge interfaces that
// bloat ICE candidate gathering on Linux Docker hosts (~70 candidates) without
// contributing usable direct P2P paths.
var virtualInterfacePrefixes = []string{
	"docker",
	"br-",
	"veth",
	"virbr",
	"cni",
	"flannel",
	"cali",
	"kube",
	"podman",
}

// shouldKeepICEInterface filters out container/virtual bridge interfaces unless
// disabled via SB_ICE_FILTER=0.
func shouldKeepICEInterface(name string) bool {
	if os.Getenv("SB_ICE_FILTER") == "0" {
		return true
	}
	lower := strings.ToLower(name)
	for _, prefix := range virtualInterfacePrefixes {
		if strings.HasPrefix(lower, prefix) {
			return false
		}
	}
	return true
}

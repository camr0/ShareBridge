package ice

import "testing"

func TestBuildICEConfig(t *testing.T) {
	const url = "stun:stun.example.com:3478"
	servers := BuildICEConfig(url)
	if len(servers) != 1 || len(servers[0].URLs) != 1 || servers[0].URLs[0] != url {
		t.Fatalf("expected only %s, got %+v", url, servers)
	}
}

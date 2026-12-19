package ice

type ICEServer struct {
	URLs []string `json:"urls"`
}

// BuildICEConfig supplies the STUN server for Direct connections.
func BuildICEConfig(stunURL string) []ICEServer {
	return []ICEServer{{URLs: []string{stunURL}}}
}

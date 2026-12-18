package turn

// Credentials holds the TURN credentials accepted by BuildICEConfig.
type Credentials struct {
	Username   string `json:"username"`
	Credential string `json:"credential"`
}

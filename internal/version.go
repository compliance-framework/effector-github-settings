package internal

// Version is set at build time (-ldflags "-X .../internal.Version=..."), by make build and
// goreleaser.
var Version = "dev"

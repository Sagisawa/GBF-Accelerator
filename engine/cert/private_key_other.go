//go:build !windows

package cert

// Existing Unix private-key creation already enforces mode 0600.
func protectPrivateKeyDirectory(string) error { return nil }

func protectPrivateKeyFile(string) error { return nil }

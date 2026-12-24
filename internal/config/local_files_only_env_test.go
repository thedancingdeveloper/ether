package config

import "testing"

func TestLocalFilesOnlyFromEnvironment(t *testing.T) {
	t.Setenv("ETHER_LOCAL_FILES_ONLY", "true")
	locks, err := integrationEnvironmentLocks()
	if err != nil {
		t.Fatal(err)
	}
	lock, ok := locks["resolver.localFilesOnly"]
	if !ok {
		t.Fatal("ETHER_LOCAL_FILES_ONLY set no lock")
	}
	cfg := Defaults(t.TempDir())
	lock.set(&cfg, lock.value)
	if !cfg.Resolver.LocalFilesOnly {
		t.Fatal("ETHER_LOCAL_FILES_ONLY=true left the setting off")
	}
}

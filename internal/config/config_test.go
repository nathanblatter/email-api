package config

import "testing"

// Uploads are buffered and cost about five times their size in memory, so
// the default cap has to stay small enough for the container to hold one.
func TestDefaultUploadCapFitsInMemory(t *testing.T) {
	t.Setenv("EMAIL_API_KEY", "k")
	t.Setenv("EMAIL_PUBLIC_URL", "")
	t.Setenv("EMAIL_MAX_UPLOAD_MB", "")
	c, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	const worstCase = 1 << 30 // 5x the cap must stay under 1 GB of the Mini's Docker VM
	if c.MaxUploadBytes*5 > worstCase {
		t.Fatalf("default EMAIL_MAX_UPLOAD_MB allows %d MB bodies (~%d MB of memory each)", c.MaxUploadBytes>>20, c.MaxUploadBytes*5>>20)
	}

	t.Setenv("EMAIL_MAX_UPLOAD_MB", "300")
	if c, err = FromEnv(); err != nil || c.MaxUploadBytes != 300<<20 {
		t.Fatalf("explicit setting must still win: %d %v", c.MaxUploadBytes, err)
	}
}

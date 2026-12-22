package config

import "testing"

// The upload cap is a product limit (the largest file that can become a
// download link). Pin the default so it only changes on purpose.
func TestUploadCapDefaultAndOverride(t *testing.T) {
	t.Setenv("EMAIL_API_KEY", "k")
	t.Setenv("EMAIL_PUBLIC_URL", "")
	t.Setenv("EMAIL_MAX_UPLOAD_MB", "")
	c, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if c.MaxUploadBytes != 1024<<20 {
		t.Fatalf("default upload cap = %d MB, want 1024", c.MaxUploadBytes>>20)
	}
	t.Setenv("EMAIL_MAX_UPLOAD_MB", "300")
	if c, err = FromEnv(); err != nil || c.MaxUploadBytes != 300<<20 {
		t.Fatalf("explicit setting must win: %d %v", c.MaxUploadBytes, err)
	}
}

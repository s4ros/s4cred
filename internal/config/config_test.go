package config

import (
	"strings"
	"testing"
)

func TestDefaultsAndOverrides(t *testing.T) {
	for _, key := range []string{"PUBLIC_ORIGIN", "DATABASE_PATH", "LISTEN_ADDR", "MAX_ACTIVE_NOTES", "MAX_ACTIVE_BYTES", "ADMIN_USERNAME", "ADMIN_PASSWORD"} {
		t.Setenv(key, "")
	}
	c, err := Load()
	if err != nil || c.PublicOrigin != "http://localhost:8080" || c.DatabasePath != "/data/notes.db" || c.ListenAddr != ":8080" || c.MaxNotes != 10000 || c.MaxBytes != 1000000000 {
		t.Fatalf("defaults: %+v, %v", c, err)
	}
	t.Setenv("PUBLIC_ORIGIN", "https://notes.example")
	t.Setenv("DATABASE_PATH", "/tmp/db")
	t.Setenv("LISTEN_ADDR", "127.0.0.1:1234")
	t.Setenv("MAX_ACTIVE_NOTES", "4")
	t.Setenv("MAX_ACTIVE_BYTES", "17")
	c, err = Load()
	if err != nil || c.PublicOrigin != "https://notes.example" || c.DatabasePath != "/tmp/db" || c.ListenAddr != "127.0.0.1:1234" || c.MaxNotes != 4 || c.MaxBytes != 17 || c.AdminUsername != "" || c.AdminPassword != "" {
		t.Fatalf("overrides: %+v, %v", c, err)
	}
}

func TestAdminCredentials(t *testing.T) {
	t.Setenv("PUBLIC_ORIGIN", "https://notes.example")
	t.Setenv("ADMIN_USERNAME", "")
	t.Setenv("ADMIN_PASSWORD", "")
	c, err := Load()
	if err != nil || c.AdminUsername != "" || c.AdminPassword != "" {
		t.Fatalf("disabled admin: %+v, %v", c, err)
	}
	t.Setenv("ADMIN_USERNAME", "operator")
	t.Setenv("ADMIN_PASSWORD", "correct horse battery")
	c, err = Load()
	if err != nil || c.AdminUsername != "operator" || c.AdminPassword != "correct horse battery" {
		t.Fatalf("enabled admin: %+v, %v", c, err)
	}
	for _, tc := range []struct {
		user, pass, want string
	}{
		{"operator", "", "invalid ADMIN_PASSWORD"},
		{"", "correct-horse-battery", "invalid ADMIN_USERNAME"},
		{"operator", "short-password", "invalid ADMIN_PASSWORD"},
		{"operator", "123456789012345", "invalid ADMIN_PASSWORD"},
		{"op erator", "correct-horse-battery", "invalid ADMIN_USERNAME"},
		{"operator", "correct\nhorse-battery", "invalid ADMIN_PASSWORD"},
		{strings.Repeat("a", 129), "correct-horse-battery", "invalid ADMIN_USERNAME"},
		{"operator", strings.Repeat("a", 257), "invalid ADMIN_PASSWORD"},
		{"operator\n", "correct-horse-battery", "invalid ADMIN_USERNAME"},
	} {
		t.Run(tc.want+"/"+tc.user, func(t *testing.T) {
			t.Setenv("ADMIN_USERNAME", tc.user)
			t.Setenv("ADMIN_PASSWORD", tc.pass)
			_, err := Load()
			if err == nil || err.Error() != tc.want {
				t.Fatalf("got %v, want %s", err, tc.want)
			}
		})
	}
}

func TestInvalidConfiguration(t *testing.T) {
	t.Setenv("ADMIN_USERNAME", "")
	t.Setenv("ADMIN_PASSWORD", "")
	for _, value := range []string{"ftp://example.com", "https://example.com/", "https://example.com/path", "https://user@example.com", "https://example.com?", "https://example.com#", "null", "https://example.com:abc"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("PUBLIC_ORIGIN", value)
			if _, err := Load(); err == nil {
				t.Fatal("invalid origin accepted")
			}
		})
	}
	for _, key := range []string{"MAX_ACTIVE_NOTES", "MAX_ACTIVE_BYTES"} {
		for _, value := range []string{"0", "-1", "invalid", "9223372036854775808"} {
			t.Run(key+value, func(t *testing.T) {
				t.Setenv(key, value)
				if _, err := Load(); err == nil {
					t.Fatal("invalid limit accepted")
				}
			})
		}
	}
}

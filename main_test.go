package main

import (
	"context"
	"testing"
)

func TestProductionFailsClosed(t *testing.T) {
	long := "0123456789abcdef0123456789abcdef"
	for name, c := range map[string]struct {
		env map[string]string
		ok  bool
	}{
		"nothing set":          {map[string]string{}, false},
		"old default secret":   {map[string]string{"JWT_SECRET": "ehecs-dev-secret-replace-in-production", "DB_DRIVER": "postgres"}, false},
		"short secret":         {map[string]string{"JWT_SECRET": "short", "DB_DRIVER": "postgres"}, false},
		"memory store":         {map[string]string{"JWT_SECRET": long, "DB_DRIVER": "memory"}, false},
		"no store":             {map[string]string{"JWT_SECRET": long}, false},
		"bad key":              {map[string]string{"JWT_PUBLIC_KEY": "x", "APP_ENV": "development"}, false},
		"bad proxies":          {map[string]string{"TRUSTED_PROXIES": "x", "APP_ENV": "development"}, false},
		"misspelt environment": {map[string]string{"APP_ENV": "dev"}, false},
		"development":          {map[string]string{"APP_ENV": "development"}, true},
	} {
		cfg, err := configure(context.Background(), func(k string) string { return c.env[k] })
		if (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
		if c.ok && cfg.RequireHTTPS {
			t.Errorf("%s: HTTPS should not be required", name)
		}
	}
}

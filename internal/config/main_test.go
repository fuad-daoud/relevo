package config

import (
	"os"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

func TestMain(m *testing.M) {
	if mode := os.Getenv(childModeEnv); mode != "" {
		os.Exit(runChild(mode))
	}
	os.Exit(dbtest.Main(m))
}

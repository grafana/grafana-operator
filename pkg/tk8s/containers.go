package tk8s

import (
	"context"
	"os"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

func GetGrafanaTestContainer(t tHelper, ctx context.Context, image string) testcontainers.Container {
	t.Helper()

	env := map[string]string{
		"GF_PLUGINS_PREINSTALL_AUTO_UPDATE": "false",
	}

	licenseKey := os.Getenv("GF_ENTERPRISE_LICENSE_TEXT")
	if licenseKey != "" {
		env["GF_ENTERPRISE_LICENSE_TEXT"] = licenseKey
	}

	c, err := testcontainers.Run(
		ctx, image,
		testcontainers.WithExposedPorts(
			"3000/tcp",
		),
		testcontainers.WithAdditionalWaitStrategy(
			wait.ForHTTP("/api/health").WithStartupTimeout(15*time.Second),
		),
		testcontainers.WithEnv(env),
	)

	require.NoError(t, err)

	return c
}

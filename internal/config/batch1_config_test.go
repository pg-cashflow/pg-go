package config

import (
	"strings"
	"testing"
)

func TestValidateForRealDeployment_MetricsAllowOpenRejectedInStagingAndProd(t *testing.T) {
	for _, env := range []string{"staging", "production"} {
		t.Run(env, func(t *testing.T) {
			t.Setenv("METRICS_ALLOW_OPEN", "true")
			cfg := Config{
				AppEnv:        env,
				MetricsSecret: "",
			}
			err := cfg.ValidateForRealDeployment()
			if err == nil || !strings.Contains(err.Error(), "METRICS_ALLOW_OPEN") {
				t.Fatalf("env=%s: expected ValidateForRealDeployment to reject METRICS_ALLOW_OPEN=true, got %v", env, err)
			}
		})
	}
}

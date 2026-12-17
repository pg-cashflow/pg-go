package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSystemdUnits_ImmutableDeploymentArtifacts(t *testing.T) {
	deployRoot := filepath.Join("..", "..", "deploy")
	var serviceFiles []string
	err := filepath.WalkDir(deployRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".service") {
			serviceFiles = append(serviceFiles, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk deploy directory: %v", err)
	}
	if len(serviceFiles) == 0 {
		t.Fatalf("expected systemd .service files under %s", deployRoot)
	}

	for _, file := range serviceFiles {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		content := string(raw)
		if !strings.Contains(content, "NoNewPrivileges=true") {
			t.Errorf("%s must set NoNewPrivileges=true", file)
		}
		if !strings.Contains(content, "ProtectSystem=strict") {
			t.Errorf("%s must set ProtectSystem=strict", file)
		}
		if strings.Contains(content, "ReadWritePaths=/opt/pg-app") {
			t.Errorf("%s must NOT grant ReadWritePaths=/opt/pg-app to application user", file)
		}
		if strings.Contains(content, "User=pgapp") {
			if !strings.Contains(content, "StateDirectory=pg-app") {
				t.Errorf("%s must set StateDirectory=pg-app for writable runtime state", file)
			}
			if !strings.Contains(content, "ReadOnlyPaths=/opt/pg-app") {
				t.Errorf("%s must set ReadOnlyPaths=/opt/pg-app", file)
			}
		}
	}

	runbookPath := filepath.Join("..", "..", "docs", "runbooks", "deploy_and_jobs.md")
	rbRaw, err := os.ReadFile(runbookPath)
	if err != nil {
		t.Fatalf("read runbook %s: %v", runbookPath, err)
	}
	rb := string(rbRaw)
	if strings.Contains(rb, "chown pgapp:pgapp /opt/pg-app") {
		t.Errorf("%s must not make pgapp owner of /opt/pg-app", runbookPath)
	}
	if !strings.Contains(rb, "chown root:root /opt/pg-app") {
		t.Errorf("%s must document root:root ownership for /opt/pg-app", runbookPath)
	}
}

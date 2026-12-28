// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	cloudauth "github.com/openriti-platform/ecosystem-modules/cloud-auth"
	"github.com/openriti-platform/ecosystem-modules/cloud-auth/internal/core"
)

// The plugin accepts each overlay's config, and each overlay runs this version.
func TestOverlays(t *testing.T) {
	setEnv(t)
	overlays, _ := filepath.Glob("../../azure/overlays/*.yaml")
	if len(overlays) == 0 {
		t.Fatal("no overlays found")
	}
	for _, overlay := range overlays {
		t.Run(filepath.Base(overlay), func(t *testing.T) {
			b, err := os.ReadFile(overlay)
			if err != nil {
				t.Fatal(err)
			}
			var components map[string]struct {
				ExtraFiles     map[string]any `yaml:"extraFiles"`
				InitContainers []struct {
					Image string `yaml:"image"`
				} `yaml:"initContainers"`
			}
			if err := yaml.Unmarshal(b, &components); err != nil {
				t.Fatal(err)
			}
			for _, c := range components {
				config, err := yaml.Marshal(c.ExtraFiles["cloud-auth-config.yaml"])
				if err != nil {
					t.Fatal(err)
				}
				file := filepath.Join(t.TempDir(), "config.yaml")
				if err := os.WriteFile(file, config, 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err := core.Load([]string{"CLOUDAUTH_CONFIG_FILE=" + file}, Cloud{}); err != nil {
					t.Error(err)
				}
				if len(c.InitContainers) != 1 || !strings.HasSuffix(c.InitContainers[0].Image, "/cloud-auth-azure:"+cloudauth.Version) {
					t.Errorf("init containers %+v: want one cloud-auth-azure:%s", c.InitContainers, cloudauth.Version)
				}
			}
		})
	}
}

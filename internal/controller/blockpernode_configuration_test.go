package controller

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

func TestBlockPerNodeConfigurationSchemas(t *testing.T) {
	name := "storage-based-remediation.medik8s.io_storagebasedremediationconfigs.yaml"
	for _, directory := range []string{"config/crd/bases", "bundle/manifests"} {
		t.Run(directory, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("..", "..", directory, name))
			if err != nil {
				t.Fatal(err)
			}
			var definition apiextensionsv1.CustomResourceDefinition
			if err := yaml.Unmarshal(data, &definition); err != nil {
				t.Fatal(err)
			}
			for _, version := range definition.Spec.Versions {
				status := version.Schema.OpenAPIV3Schema.Properties["status"].Properties["storageValidation"]
				for field, want := range map[string]string{"concurrentReadable": "boolean", "storageClassName": "string", "storageClassUID": "string"} {
					property, exists := status.Properties[field]
					if !exists || property.Type != want || slices.Contains(status.Required, field) {
						t.Fatalf("%s %s must be an optional %s: %+v", version.Name, field, want, property)
					}
				}
			}
		})
	}
}

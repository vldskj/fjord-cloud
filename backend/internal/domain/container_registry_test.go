package domain

import "testing"

// As the container runtime reads an address (github.com/distribution/reference, splitDockerDomain).
func TestContainerImageRegistry(t *testing.T) {
	for image, want := range map[string]string{
		"nginx": "docker.io", "nginx:1.27": "docker.io", "acme/api": "docker.io", "ghcr.io/acme/api:2": "ghcr.io",
		"localhost/a": "localhost", "registry:5000/a": "registry:5000", "10.0.0.1/a": "10.0.0.1", "[::1]:5000/a": "[::1]:5000", "Registry/a": "Registry",
	} {
		if got := ContainerImageRegistry(image); got != want {
			t.Errorf("%s: %s, want %s", image, got, want)
		}
	}
}

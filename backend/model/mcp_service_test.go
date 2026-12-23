package model

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPackageServiceNames(t *testing.T) {
	for _, test := range []struct {
		source, display, wantName, wantDisplay string
	}{
		{"https://private-user:private-pass@example.test/tool.whl?key=private-key#private-ref", "", "https:-example.test-tool.whl", "https://example.test/tool.whl"},
		{"tool @ https://example.test/tool.whl?key=private-key", "", "tool", "tool"},
		{"https://example.test/tool.whl?key=private-key", "Custom", "https:-example.test-tool.whl", "Custom"},
		{"https://example.test/tool.whl?key=private-key", " https://example.test/tool.whl?key=private-key ", "https:-example.test-tool.whl", "https://example.test/tool.whl"},
		{"https://example.test/tool.whl#private-fragment", "", "https:-example.test-tool.whl", "https://example.test/tool.whl"},
		{"@scope/tool", "", "@scope-tool", "@scope/tool"},
	} {
		name, display, err := PackageServiceNames(test.source, test.display)
		require.NoError(t, err)
		require.Equal(t, test.wantName, name)
		require.Equal(t, test.wantDisplay, display)
	}
	_, _, err := PackageServiceNames("https://%zz@example.test/tool.whl?key=private-key", "")
	require.Error(t, err)
	require.NotContains(t, err.Error(), "private-key")
}

func TestPublicNamesRedactLegacyImports(t *testing.T) {
	for _, installed := range []MCPService{
		{Name: "https:-private-user@example.test-tool", DisplayName: "https:-private-user@example.test-tool", SourcePackageName: "https:-private-user@example.test-tool"},
		{Name: "https:-example.test-tool?key=private-key", DisplayName: "Custom"},
		{Name: "tool", DisplayName: " https://example.test/tool?key=private-key ", SourcePackageName: "https://example.test/tool?key=private-key"},
		{Name: "tool", DisplayName: "https://private-user@example.test/tool"},
	} {
		name, display := installed.PublicNames()
		require.NotContains(t, name, "private-")
		require.NotContains(t, display, "private-")
		require.NotEmpty(t, display)
		if installed.Name == "tool" {
			require.Equal(t, installed.Name, name)
		} else {
			require.Empty(t, name)
		}
	}
}

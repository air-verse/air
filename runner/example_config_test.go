package runner

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/pelletier/go-toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestExampleConfigMatchesSchema keeps air_example.toml and Config in sync in
// both directions, so a new, renamed or removed key cannot miss the example.
func TestExampleConfigMatchesSchema(t *testing.T) {
	t.Parallel()

	// Keys left out of the example on purpose.
	omitted := map[string]string{
		"color.app":           "has no effect",
		"misc.startup_banner": "commented out, because setting it replaces the default banner",
	}

	data, err := os.ReadFile(filepath.Join("..", "air_example.toml"))
	require.NoError(t, err)
	tree, err := toml.LoadBytes(data)
	require.NoError(t, err)

	var cfg Config
	require.NoError(t, toml.NewDecoder(bytes.NewReader(data)).Strict(true).Decode(&cfg),
		"air_example.toml sets a key that Config does not have: remove or rename it")

	keys := flatConfig(Config{})
	for key := range keys {
		if _, ok := omitted[key]; ok {
			assert.False(t, tree.Has(key), "%s is in air_example.toml: drop it from omitted", key)
			continue
		}
		assert.True(t, tree.Has(key), "%s is missing from air_example.toml: add it with a comment", key)
	}
	for key := range omitted {
		assert.Contains(t, keys, key, "%s is not a Config key: drop it from omitted", key)
	}
}

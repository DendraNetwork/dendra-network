package podtool

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
)

// What the tool is started with, inside its root: the service search-tool of deploy/mainnet-miner/docker-compose.yml, and what
// the image sets by itself.
var (
	command  = []string{"/usr/local/searxng/.venv/bin/granian", "searx.webapp:app"}
	settings = []string{
		"PATH=/usr/bin:/bin",
		"HOME=/tmp",
		"SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt",
		"PYTHONDONTWRITEBYTECODE=1",
		"SEARXNG_SETTINGS_PATH=/run/settings.yml",
		"GRANIAN_INTERFACE=wsgi",
		"GRANIAN_WEBSOCKETS=false",
		"GRANIAN_BLOCKING_THREADS=4",
		"GRANIAN_BLOCKING_THREADS_IDLE_TIMEOUT=5m",
		"GRANIAN_UDS=/run/ask/ask.sock",
		"GRANIAN_UDS_PERMISSIONS=438",
	}
)

// environment is what the tool is told. It keeps in /tmp a mark of some queries, made with the secret of its settings, which every
// kit has: whoever reads this pod's disk could try queries against it. A secret drawn at each start, and kept nowhere, takes its place.
func environment() []string { return append(slices.Clone(settings), "SEARXNG_SECRET="+rand.Text()) }

// searchTool is SearXNG in the folder with the files of its image. What docker-compose.yml lets it write is what it has here.
func searchTool(root string) program {
	return program{
		Name: "search tool", User: User, Root: root, Folder: "/usr/local/searxng", UnixOnly: true, Addresses: addressesMax, Command: command,
		environment: environment,
		folders: []folder{
			{path: filepath.Join(root, "run/ask"), group: User, mode: 0o755, most: socketsMax},
			{path: filepath.Join(root, "tmp"), group: User, mode: 0o755, most: fileMax},
		},
	}
}

func keepTool(ctx context.Context, root string, say io.Writer) error {
	if user := os.Geteuid(); user != 0 {
		return fmt.Errorf("it was started by user %d and needs 0, root: only root can shut the search tool in its folder", user)
	}
	// The image opens this one to everyone.
	if err := os.Chmod(filepath.Join(root, "var/tmp"), 0o755); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return searchTool(root).keep(ctx, say)
}

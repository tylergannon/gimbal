package devgenerate

import (
	"context"
	"crypto/sha256"
	"errors"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
)

// Schema generation uses the pinned standalone source-first tool so all rules
// in schema.go stay authoritative. Snapshot only that producer's fixed owned
// outputs, including partial publication on command failure. Polytype itself
// suppresses equal writes and uses its persistent result caches.
func (g *Generator) schema(ctx context.Context, p producer) (bool, error) {
	before, err := snapshot(g.root, p.outputs)
	if err != nil {
		return false, err
	}
	cmd := exec.CommandContext(ctx, g.goCommand, "tool", "polytype", "--validate")
	cmd.Dir = filepath.Join(g.root, p.dir)
	cmd.Stdout, cmd.Stderr = diagnostics, diagnostics
	commandErr := cmd.Run()
	after, err := snapshot(g.root, p.outputs)
	return !maps.Equal(before, after), errors.Join(commandErr, err)
}

func snapshot(root string, outputs []string) (map[string][32]byte, error) {
	result := map[string][32]byte{}
	for _, output := range outputs {
		err := filepath.WalkDir(filepath.Join(root, output), func(path string, d fs.DirEntry, err error) error {
			if os.IsNotExist(err) {
				return nil
			}
			if err != nil {
				return err
			}
			if !d.IsDir() {
				raw, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				result[path] = sha256.Sum256(raw)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

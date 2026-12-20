package controller

import (
	"archive/tar"
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"path"
	"strings"
)

// validateCatalogueArchive verifies a base64-encoded catalogue tar before it
// is archived or handed to a migration Job's untar initContainer. Only
// regular files and directories with relative, in-tree paths are accepted;
// absolute paths, traversal, symlinks, hardlinks, and device/FIFO entries are
// rejected before any tar extraction can run in a pod.
func validateCatalogueArchive(data string) error {
	trimmed := strings.TrimSpace(data)
	if trimmed == "" {
		return fmt.Errorf("catalogue archive is empty")
	}

	raw, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil {
		return fmt.Errorf("decode catalogue archive base64: %w", err)
	}

	tr := tar.NewReader(bytes.NewReader(raw))
	entries := 0
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read catalogue archive tar: %w", err)
		}
		if err := validateCatalogueTarEntry(hdr); err != nil {
			return err
		}
		entries++
	}

	if entries == 0 {
		return fmt.Errorf("catalogue archive contains no entries")
	}

	return nil
}

func validateCatalogueTarEntry(hdr *tar.Header) error {
	name := hdr.Name
	if name == "" || path.IsAbs(name) || strings.Contains(name, `\`) {
		return fmt.Errorf("catalogue archive contains unsafe path %q", name)
	}

	clean := path.Clean(name)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("catalogue archive path %q escapes extraction directory", name)
	}

	switch hdr.Typeflag {
	// tar.Reader normalizes the legacy TypeRegA ('\x00') to TypeReg on read.
	case tar.TypeDir, tar.TypeReg:
		return nil
	default:
		return fmt.Errorf("catalogue archive entry %q has unsupported type %d", name, hdr.Typeflag)
	}
}

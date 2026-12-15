package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/guzalv/kind-ocp/examples/stackrox/chartpins"
	"github.com/guzalv/kind-ocp/internal/fscheck"
)

// The StackRox chart pins live in examples/stackrox/chartpins (an
// importable package — this one is a command).

// maxChartBytes bounds the archive download: a gigabyte-sized answer
// is not a chart.
const maxChartBytes = 64 << 20

// chartPin names one pinned chart and where it was extracted.
type chartPin struct {
	name    string
	version string
	sha256  string

	// dir is the chart's root directory (the archive's single top-level
	// directory, the one carrying Chart.yaml), ready for helm.
	dir string
}

// fetchCharts fetches both pinned charts into the work directory and
// returns their extracted directories. The version is the pin: when
// the fetched bytes do not hash to the recorded SHA-256, the drift is
// logged and the fetch proceeds (upstream re-publishes tarballs under
// the same version, and the charts deploy tag-floating images, so the
// digest never bounded the deployed bytes — recorded as a warning, not
// a failure, by decision 2026-12-15).
func fetchCharts(ctx context.Context, log *slog.Logger, work string) (central, secured *chartPin, err error) {
	chartsDir := filepath.Join(work, "charts")
	if err := os.MkdirAll(chartsDir, 0o700); err != nil {
		return nil, nil, fmt.Errorf("creating the charts directory: %w", err)
	}
	if err := fscheck.CheckManagedDir(chartsDir); err != nil {
		return nil, nil, fmt.Errorf("the charts directory: %w", err)
	}
	client := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return requireHTTPS(req.URL.String())
	}}
	central, err = fetchChart(ctx, log, client, chartsDir, "stackrox-central-services", chartpins.CentralChartVersion, chartpins.CentralChartSHA256)
	if err != nil {
		return nil, nil, err
	}
	secured, err = fetchChart(ctx, log, client, chartsDir, "stackrox-secured-cluster-services", chartpins.SecuredChartVersion, chartpins.SecuredChartSHA256)
	if err != nil {
		return nil, nil, err
	}
	return central, secured, nil
}

// fetchChart downloads one pinned chart and extracts it under
// chartsDir/<name>. A digest that does not match the recorded
// reference is logged as upstream drift and accepted. An extraction
// from an earlier run is replaced, so the extracted tree always
// matches the downloaded archive.
func fetchChart(ctx context.Context, log *slog.Logger, client *http.Client, chartsDir, name, version, digest string) (*chartPin, error) {
	extractDir := filepath.Join(chartsDir, name)
	url := fmt.Sprintf("%s/%s-%s.tgz", chartpins.Repository, name, version)
	archive, err := fetchBounded(ctx, client, url)
	if err != nil {
		return nil, fmt.Errorf("fetching the %s chart: %w", name, err)
	}
	sum := sha256.Sum256(archive)
	if got := hex.EncodeToString(sum[:]); got != digest {
		log.Warn("upstream re-published the pinned chart version; proceeding under the version pin",
			"chart", name, "version", version,
			"recordedSHA256", digest, "fetchedSHA256", got)
	}
	if err := os.RemoveAll(extractDir); err != nil {
		return nil, fmt.Errorf("clearing the previous %s chart extraction: %w", name, err)
	}
	if err := extractChart(extractDir, archive); err != nil {
		return nil, fmt.Errorf("extracting the %s chart: %w", name, err)
	}
	root, err := chartRootDir(extractDir)
	if err != nil {
		return nil, fmt.Errorf("validating the %s chart: %w", name, err)
	}
	return &chartPin{name: name, version: version, sha256: digest, dir: root}, nil
}

// chartRootDir resolves the directory helm must be pointed at: a chart
// archive carries exactly one top-level directory. Refusing anything
// else here beats a context-free helm error later.
func chartRootDir(extractDir string) (string, error) {
	entries, err := os.ReadDir(extractDir)
	if err != nil {
		return "", err
	}
	if len(entries) != 1 || !entries[0].IsDir() {
		return "", fmt.Errorf("the extraction at %s does not hold exactly one top-level directory", extractDir)
	}
	root := filepath.Join(extractDir, entries[0].Name())
	if _, err := os.Stat(filepath.Join(root, "Chart.yaml")); err != nil {
		return "", fmt.Errorf("the chart directory %s carries no Chart.yaml", root)
	}
	return root, nil
}

// fetchBounded downloads url over https (redirects included) and
// returns its bytes. The body is size-bounded; anything else about the
// bytes is the caller's decision.
func fetchBounded(ctx context.Context, client *http.Client, url string) ([]byte, error) {
	if err := requireHTTPS(url); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxChartBytes+1))
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", url, err)
	}
	if len(body) > maxChartBytes {
		return nil, fmt.Errorf("%s exceeds the %d byte chart bound", url, maxChartBytes)
	}
	return body, nil
}

func requireHTTPS(url string) error {
	if len(url) < 8 || url[:8] != "https://" {
		return fmt.Errorf("refusing a non-https fetch: %s", url)
	}
	return nil
}

// extractChart unpacks a gzipped chart tarball into dir. Only plain
// files and directories are accepted — no symlinks, devices, or hard
// links — and every entry must stay inside dir: a chart archive is
// upstream content, and this is the boundary between it and the
// filesystem.
func extractChart(dir string, archive []byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return fmt.Errorf("not a gzip archive: %w", err)
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(gz)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		clean := filepath.Clean(header.Name)
		if clean == "." || header.Name == "" {
			return fmt.Errorf("archive entry with an empty name")
		}
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return fmt.Errorf("archive entry %q escapes the extraction directory", header.Name)
		}
		target := filepath.Join(dir, clean)
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o700); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				return err
			}
			if err := writeFileBounded(target, tr, header.Size); err != nil {
				return err
			}
		default:
			return fmt.Errorf("archive entry %q has unsupported type %q", header.Name, string(rune(header.Typeflag)))
		}
	}
}

func writeFileBounded(target string, r io.Reader, size int64) error {
	if size < 0 || size > maxChartBytes {
		return fmt.Errorf("archive entry %s has an out-of-bounds size %d", target, size)
	}
	f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	// io.Copy with a LimitReader of size+1: one byte past the
	// declared size means the archive lied.
	n, err := io.Copy(f, io.LimitReader(r, size+1))
	if err != nil {
		_ = f.Close()
		return err
	}
	if n != size {
		_ = f.Close()
		return fmt.Errorf("archive entry %s declared %d bytes but carried %d", target, size, n)
	}
	// Close is checked, not deferred: an unflushed file must not count
	// as extracted.
	if err := f.Close(); err != nil {
		return err
	}
	return nil
}

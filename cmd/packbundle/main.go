package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

type bundleItem struct {
	srcPath   string
	tarPath   string
	mode      int64
	normalize bool // convert CRLF -> LF for Linux scripts/configs
}

func main() {
	binPath := flag.String("bin", "dist/iselb-linux-amd64", "path to compiled Linux amd64 iselb binary")
	outPath := flag.String("out", "dist/iselb-ubuntu-bundle.tar.gz", "output tar.gz path")
	flag.Parse()

	items := []bundleItem{
		{srcPath: *binPath, tarPath: "iselb-bundle/iselb", mode: 0o755, normalize: false},
		{srcPath: "deploy/install.sh", tarPath: "iselb-bundle/install.sh", mode: 0o755, normalize: true},
		{srcPath: "deploy/templates/setup-routing.sh", tarPath: "iselb-bundle/templates/setup-routing.sh", mode: 0o755, normalize: true},
		{srcPath: "deploy/templates/iselb-transparent.sh", tarPath: "iselb-bundle/templates/iselb-transparent.sh", mode: 0o755, normalize: true},
		{srcPath: "deploy/templates/iselb-set-vip.sh", tarPath: "iselb-bundle/templates/iselb-set-vip.sh", mode: 0o755, normalize: true},
		{srcPath: "deploy/templates/99-iselb-sysctl.conf", tarPath: "iselb-bundle/templates/99-iselb-sysctl.conf", mode: 0o644, normalize: true},
		{srcPath: "deploy/templates/iselb.nft.tmpl", tarPath: "iselb-bundle/templates/iselb.nft.tmpl", mode: 0o644, normalize: true},
		{srcPath: "deploy/templates/keepalived.conf.tmpl", tarPath: "iselb-bundle/templates/keepalived.conf.tmpl", mode: 0o644, normalize: true},
		{srcPath: "deploy/templates/iselb.service", tarPath: "iselb-bundle/templates/iselb.service", mode: 0o644, normalize: true},
		{srcPath: "configs/config.example.yaml", tarPath: "iselb-bundle/config.example.yaml", mode: 0o644, normalize: true},
		{srcPath: "README.md", tarPath: "iselb-bundle/README.md", mode: 0o644, normalize: true},
		{srcPath: "docs/DEPLOYMENT_GUIDE.md", tarPath: "iselb-bundle/DEPLOYMENT_GUIDE.md", mode: 0o644, normalize: true},
	}

	if err := os.MkdirAll(filepath.Dir(*outPath), 0o755); err != nil {
		fatalf("mkdir output dir: %v", err)
	}
	f, err := os.Create(*outPath)
	if err != nil {
		fatalf("create %s: %v", *outPath, err)
	}
	defer f.Close()

	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	now := time.Now().UTC()

	for _, dir := range []string{"iselb-bundle", "iselb-bundle/templates"} {
		if err := tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeDir,
			Name:     dir + "/",
			Mode:     0o755,
			ModTime:  now,
		}); err != nil {
			fatalf("write dir header %s: %v", dir, err)
		}
	}

	for _, it := range items {
		raw, err := os.ReadFile(it.srcPath)
		if err != nil {
			fatalf("read %s: %v", it.srcPath, err)
		}
		if it.normalize {
			raw = bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
		}
		hdr := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     it.tarPath,
			Mode:     it.mode,
			Size:     int64(len(raw)),
			ModTime:  now,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			fatalf("write header %s: %v", it.tarPath, err)
		}
		if _, err := tw.Write(raw); err != nil {
			fatalf("write body %s: %v", it.tarPath, err)
		}
	}

	if err := tw.Close(); err != nil {
		fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		fatalf("close gzip: %v", err)
	}
	fmt.Printf("Created %s (%d files, POSIX modes + Unix LF normalized)\n", *outPath, len(items))
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "packbundle error: "+format+"\n", args...)
	os.Exit(1)
}

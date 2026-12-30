package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFileMD5AndDefaults(t *testing.T) {
	p := filepath.Join(t.TempDir(), "test.bin")
	if err := os.WriteFile(p, []byte("takt-speaker"), 0o600); err != nil {
		t.Fatal(err)
	}
	sum, n, err := fileMD5(p)
	if err != nil || n != 12 || len(sum) != 32 {
		t.Fatalf("unexpected md5 result: sum=%q n=%d err=%v", sum, n, err)
	}
	if defaultSSHKey() == "" {
		t.Fatalf("empty default SSH key")
	}
}

func TestLocalSubnetPrefixes(t *testing.T) {
	_ = localSubnetPrefixes()
}

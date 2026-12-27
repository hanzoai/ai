// Copyright 2026 Hanzo AI Inc. All Rights Reserved.

package util

import (
	"os"
	"testing"
)

// The geo database is optional and its download runs in a goroutine of its own, so
// a data folder that cannot be made must not end the process.
func TestGeoDownloadSurvivesAFolderItCannotMake(t *testing.T) {
	base := t.TempDir()
	if err := os.Chmod(base, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Setenv("frontendBaseDir", base)
	downloadMaxmindFiles(false, false)
}

// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package txt

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"

	"hanzo.ai/ai/i18n"
)

func writeDocxFixture(t *testing.T, name string, files map[string]string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for entryName, content := range files {
		w, err := zw.Create(entryName)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func disableMarkitdown(t *testing.T) {
	t.Helper()
	orig := markitdownExists
	markitdownExists = false
	t.Cleanup(func() {
		markitdownExists = orig
	})
}

func TestGetTextFromDocxMultiParagraphMultiRun(t *testing.T) {
	disableMarkitdown(t)

	docXML := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:body>
    <w:p>
      <w:r><w:t xml:space="preserve">Hello </w:t></w:r>
      <w:r><w:t>world &amp; friends</w:t></w:r>
    </w:p>
    <w:p>
      <w:r>
        <w:t>Col1</w:t>
        <w:tab/>
        <w:t>Col2</w:t>
        <w:br/>
        <w:t>NextLine</w:t>
      </w:r>
    </w:p>
    <w:p>
      <w:r><w:t>Final paragraph</w:t></w:r>
    </w:p>
  </w:body>
</w:document>`

	path := writeDocxFixture(t, "sample.docx", map[string]string{
		"word/document.xml": docXML,
	})

	got, err := GetTextFromDocx(path, "en")
	if err != nil {
		t.Fatalf("GetTextFromDocx returned unexpected error: %v", err)
	}

	want := "Hello world & friends\n\nCol1\tCol2\nNextLine\nFinal paragraph\n"
	if got != want {
		t.Fatalf("GetTextFromDocx() =\n%q\nwant:\n%q", got, want)
	}
}

func TestGetTextFromDocxEmpty(t *testing.T) {
	disableMarkitdown(t)

	docXML := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:body/>
</w:document>`

	path := writeDocxFixture(t, "empty.docx", map[string]string{
		"word/document.xml": docXML,
	})

	_, err := GetTextFromDocx(path, "en")
	if err == nil {
		t.Fatal("expected error for empty docx, got nil")
	}

	wantErr := i18n.Translate("en", "txt:.docx file is empty")
	if err.Error() != wantErr {
		t.Fatalf("error = %q, want %q", err.Error(), wantErr)
	}
}

func TestGetTextFromDocxMalformed(t *testing.T) {
	disableMarkitdown(t)

	dir := t.TempDir()
	nonZip := filepath.Join(dir, "not-a-zip.docx")
	if err := os.WriteFile(nonZip, []byte("plain text, not a zip archive"), 0o600); err != nil {
		t.Fatal(err)
	}

	missingDocXML := writeDocxFixture(t, "missing-doc.docx", map[string]string{
		"other.xml": "<root/>",
	})

	badXML := writeDocxFixture(t, "bad-xml.docx", map[string]string{
		"word/document.xml": "<w:document><w:body><w:p><w:r><w:t>unclosed",
	})

	cases := []struct {
		name string
		path string
	}{
		{"non-zip", nonZip},
		{"missing-file", filepath.Join(dir, "does-not-exist.docx")},
		{"missing-document-xml", missingDocXML},
		{"malformed-xml", badXML},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := GetTextFromDocx(tc.path, "en"); err == nil {
				t.Errorf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

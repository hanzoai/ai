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
)

func TestGetTextFromDocx_StdlibXML(t *testing.T) {
	prev := markitdownExists
	markitdownExists = false
	defer func() { markitdownExists = prev }()

	writeDocx := func(name, docXML string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), name)
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(f)
		w, err := zw.Create("word/document.xml")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(docXML)); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		return p
	}

	p := writeDocx("sample.docx", `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:body>
    <w:p><w:r><w:t>Hello</w:t></w:r></w:p>
    <w:p><w:r><w:t>A</w:t></w:r><w:r><w:tab/><w:t>B</w:t><w:br/><w:t>C</w:t></w:r></w:p>
  </w:body>
</w:document>`)

	got, err := GetTextFromDocx(p, "en")
	if err != nil {
		t.Fatalf("GetTextFromDocx: %v", err)
	}
	want := "Hello\nA\tB\nC\n\n"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	empty := writeDocx("empty.docx", `<?xml version="1.0"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body/></w:document>`)
	if _, err := GetTextFromDocx(empty, "en"); err == nil {
		t.Fatal("expected error for empty .docx")
	}
}

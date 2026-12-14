// Copyright 2023-2025 Hanzo AI Inc. All Rights Reserved.
// Portions Copyright 2023 The OpenAgent Authors. All Rights Reserved.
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
	"encoding/xml"
	"fmt"
	"io"
	"strings"

	"hanzo.ai/ai/i18n"
)

const maxDocxXMLSize = 64 << 20 // 64 MiB decompressed limit for word/document.xml

const (
	wordMLTransitionalNS = "http://schemas.openxmlformats.org/wordprocessingml/2006/main"
	wordMLStrictNS       = "http://purl.oclc.org/ooxml/wordprocessingml/main"
)

func isWordML(name xml.Name) bool {
	return name.Space == "" || name.Space == "w" || name.Space == wordMLTransitionalNS || name.Space == wordMLStrictNS
}

type docxParagraph struct {
	text     strings.Builder
	runs     int
	runDepth int
}

func GetTextFromDocx(path string, lang string) (string, error) {
	if markitdownExists {
		return GetTextFromMarkitdown(path, lang)
	}

	r, err := zip.OpenReader(path)
	if err != nil {
		return "", err
	}
	defer r.Close()

	var docFile *zip.File
	for _, f := range r.File {
		if f.Name == "word/document.xml" {
			docFile = f
			break
		}
	}
	if docFile == nil {
		return "", fmt.Errorf("docx missing word/document.xml")
	}

	rc, err := docFile.Open()
	if err != nil {
		return "", err
	}
	defer rc.Close()

	paragraphs, err := parseDocxDocumentXML(rc)
	if err != nil {
		return "", err
	}

	if len(paragraphs) == 0 {
		return "", fmt.Errorf("%s", i18n.Translate(lang, "txt:.docx file is empty"))
	}

	return strings.Join(paragraphs, ""), nil
}

func parseDocxDocumentXML(r io.Reader) ([]string, error) {
	limited := &io.LimitedReader{R: r, N: maxDocxXMLSize + 1}
	decoder := xml.NewDecoder(limited)

	var paragraphs []string
	var pStack []*docxParagraph

	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			if limited.N <= 0 {
				return nil, fmt.Errorf("docx word/document.xml exceeds maximum size of %d bytes", maxDocxXMLSize)
			}
			return nil, err
		}

		switch tok := token.(type) {
		case xml.StartElement:
			if !isWordML(tok.Name) {
				continue
			}
			switch tok.Name.Local {
			case "p":
				pStack = append(pStack, &docxParagraph{})
			case "r":
				if len(pStack) > 0 {
					cur := pStack[len(pStack)-1]
					cur.runs++
					cur.runDepth++
				}
			case "t":
				if len(pStack) > 0 && pStack[len(pStack)-1].runDepth > 0 {
					var text string
					if err := decoder.DecodeElement(&text, &tok); err != nil {
						if limited.N <= 0 {
							return nil, fmt.Errorf("docx word/document.xml exceeds maximum size of %d bytes", maxDocxXMLSize)
						}
						return nil, err
					}
					pStack[len(pStack)-1].text.WriteString(text)
				}
			case "tab":
				if len(pStack) > 0 && pStack[len(pStack)-1].runDepth > 0 {
					pStack[len(pStack)-1].text.WriteByte('\t')
				}
			case "br", "cr":
				if len(pStack) > 0 && pStack[len(pStack)-1].runDepth > 0 {
					pStack[len(pStack)-1].text.WriteByte('\n')
				}
			}
		case xml.EndElement:
			if !isWordML(tok.Name) {
				continue
			}
			switch tok.Name.Local {
			case "r":
				if len(pStack) > 0 && pStack[len(pStack)-1].runDepth > 0 {
					pStack[len(pStack)-1].runDepth--
				}
			case "p":
				if len(pStack) > 0 {
					cur := pStack[len(pStack)-1]
					pStack = pStack[:len(pStack)-1]
					if cur.runs > 1 {
						paragraphs = append(paragraphs, cur.text.String()+"\n\n")
					} else {
						paragraphs = append(paragraphs, cur.text.String()+"\n")
					}
				}
			}
		}
	}

	if limited.N <= 0 {
		return nil, fmt.Errorf("docx word/document.xml exceeds maximum size of %d bytes", maxDocxXMLSize)
	}

	return paragraphs, nil
}

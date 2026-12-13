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
		return "", fmt.Errorf("%s", i18n.Translate(lang, "txt:.docx file is empty"))
	}

	rc, err := docFile.Open()
	if err != nil {
		return "", err
	}
	defer rc.Close()

	paragraphs, err := parseDocxParagraphs(rc)
	if err != nil {
		return "", err
	}

	if len(paragraphs) == 0 {
		return "", fmt.Errorf("%s", i18n.Translate(lang, "txt:.docx file is empty"))
	}

	return strings.Join(paragraphs, ""), nil
}

func parseDocxParagraphs(rc io.Reader) ([]string, error) {
	dec := xml.NewDecoder(rc)
	var paragraphs []string
	var inPara, inRun, inText bool
	var runCount int
	var paraText strings.Builder

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}

		switch el := tok.(type) {
		case xml.StartElement:
			switch el.Name.Local {
			case "p":
				inPara = true
				runCount = 0
				paraText.Reset()
			case "r":
				if inPara {
					inRun = true
					runCount++
				}
			case "t":
				if inPara && inRun {
					inText = true
				}
			case "tab":
				if inPara && inRun {
					paraText.WriteByte('\t')
				}
			case "br", "cr":
				if inPara && inRun {
					paraText.WriteByte('\n')
				}
			}
		case xml.CharData:
			if inText {
				paraText.Write(el)
			}
		case xml.EndElement:
			switch el.Name.Local {
			case "t":
				inText = false
			case "r":
				inRun = false
			case "p":
				if inPara {
					if runCount > 1 {
						paragraphs = append(paragraphs, paraText.String()+"\n\n")
					} else {
						paragraphs = append(paragraphs, paraText.String()+"\n")
					}
					inPara = false
				}
			}
		}
	}

	return paragraphs, nil
}

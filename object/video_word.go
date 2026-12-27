// Copyright 2023-2025 Hanzo AI Inc. All Rights Reserved.
// Portions Copyright 2023 The OpenAgent Authors. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package object

import (
	"unicode"
)

func isPunctuation(r rune) bool {
	return !unicode.IsLetter(r) && !unicode.IsNumber(r)
}

func isNumber(s string) bool {
	for _, r := range s {
		if !unicode.IsNumber(r) {
			return false
		}
	}
	return true
}

func isCJKRune(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana)
}

// segmentWords splits text into Unicode words without requiring an external
// dictionary. Non-CJK letter/number runs become single tokens; CJK runs emit
// overlapping bigrams (matching len(word) > 3 filtering used by word clouds).
func segmentWords(text string) []string {
	var words []string
	var buf []rune
	var cjk []rune

	flushWord := func() {
		if len(buf) > 0 {
			words = append(words, string(buf))
			buf = buf[:0]
		}
	}
	flushCJK := func() {
		if len(cjk) >= 2 {
			for i := 0; i+1 < len(cjk); i++ {
				words = append(words, string(cjk[i:i+2]))
			}
		} else if len(cjk) == 1 {
			words = append(words, string(cjk))
		}
		cjk = cjk[:0]
	}

	for _, r := range text {
		switch {
		case isCJKRune(r):
			flushWord()
			cjk = append(cjk, r)
		case isPunctuation(r):
			flushWord()
			flushCJK()
		default:
			flushCJK()
			buf = append(buf, r)
		}
	}
	flushWord()
	flushCJK()
	return words
}

func (v *Video) PopulateWordCountMap(lang string) error {
	if len(v.Segments) == 0 {
		return nil
	}
	v.WordCountMap = map[string]int{}
	for _, segment := range v.Segments {
		for _, word := range segmentWords(segment.Text) {
			if len(word) > 3 && !isPunctuation([]rune(word)[0]) && !isNumber(word) {
				v.WordCountMap[word]++
			}
		}
	}
	return nil
}

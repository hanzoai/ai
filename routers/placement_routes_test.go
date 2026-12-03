// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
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

package routers

import (
	"testing"

	"github.com/hanzoai/ai/controllers"
)

// sendsContent are the handlers that show a request's content to a model or an
// embedder. Every address the route table registers for one of them must be held
// by placement (controllers.PlacedPath, PlacedMethod); a handler added here without
// its routes placed, or a new route to one of these, fails below. The public doors
// (ChatCompletionsPublic, AudioTranscriptionsPublic) carry no org and so no policy.
var sendsContent = map[string]bool{
	"ChatCompletions": true, "AnthropicMessages": true, "Responses": true,
	"Embeddings": true, "Rerank": true, "Decisions": true,
	"ImagesGenerations": true, "VideosGenerations": true, "ThreeDGenerations": true,
	"AudioSpeech": true, "AudioTranscriptions": true, "AudioTranscript": true, "AudioMedia": true,
	"RagEmbed": true, "IngestDocs": true, "RagQuery": true, "RagQueryMultiple": true,
	"SearchDocs": true, "IndexDocs": true,
	"MemoryRemember": true, "MemorySearch": true, "MemoryRecall": true, "MemoryUpdate": true,
}

func TestEveryInferenceRouteIsPlaced(t *testing.T) {
	seen := map[string]bool{}
	for _, w := range wired {
		if !sendsContent[w.Handler] {
			continue
		}
		seen[w.Handler] = true
		path := w.Path
		if len(path) > 4 && path[len(path)-4:] == "/:id" {
			path = path[:len(path)-4] + "/x" // a member address, as a request names it
		}
		if !controllers.PlacedPath(path) || !controllers.PlacedMethod(w.Method, path) {
			t.Errorf("%s %s reaches %s, which shows content to a model, and placement does not hold it", w.Method, w.Path, w.Handler)
		}
	}
	for h := range sendsContent {
		if !seen[h] {
			t.Errorf("%s is listed as sending content but no route reaches it — remove it or wire it", h)
		}
	}
}

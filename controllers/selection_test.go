package controllers

import (
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"hanzo.ai/account"

	iam "hanzo.ai/ai/internal/iam"
)

// A write that names an org the caller may not act in is refused. Naming none,
// their own, or one they belong to is as before.
func TestAWriteUnderAForeignSelectionIsRefused(t *testing.T) {
	withStore(t)
	people := withIAM(t)
	bob := people.signedInOrgs(t, &iam.User{Owner: "hanzo", Name: "bob"}, account.OrgRef{Org: "bob", Role: "owner"}, account.OrgRef{Org: "acme", Role: "admin"})
	for name, write := range map[string]func(*ApiController){
		"finetune create":       (*ApiController).CreateFinetuneJob,
		"finetune cancel":       (*ApiController).CancelFinetuneJob,
		"finetune deploy":       (*ApiController).DeployFinetuneJob,
		"chat create":           (*ApiController).AddChat,
		"chat update":           (*ApiController).UpdateChat,
		"chat delete":           (*ApiController).DeleteChat,
		"memory remember":       (*ApiController).MemoryRemember,
		"memory update":         (*ApiController).MemoryUpdate,
		"memory delete":         (*ApiController).MemoryDelete,
		"connection add":        (*ApiController).AddAIConnection,
		"connection delete":     (*ApiController).DeleteAIConnection,
		"placement set":         (*ApiController).SetPlacement,
		"thread create":         (*ApiController).CreateThread,
		"thread append":         (*ApiController).AppendThread,
		"thread grant":          (*ApiController).AddThreadGrant,
		"file update":           (*ApiController).UpdateTreeFile,
		"file add":              (*ApiController).AddTreeFile,
		"file delete":           (*ApiController).DeleteTreeFile,
		"training contribution": (*ApiController).UpdateTrainingContribution,
		"routing data delete":   (*ApiController).DeleteMyRoutingData,
		"router config":         (*ApiController).RouterConfigBridge,
	} {
		send := func(org string) int {
			c := as(visit(http.MethodPost, "/v1/ai/x"), bob)
			c.Fiber().Request().SetBody([]byte(`{}`))
			if org != "" {
				c.Fiber().Request().Header.Set("X-Org-Id", org)
			}
			write(c)
			return answered(c)
		}
		if got := send("victim"); got != http.StatusForbidden {
			t.Errorf("%s under victim: %d, want 403", name, got)
		}
		none := send("")
		for _, org := range []string{"bob", "acme"} {
			// The admin gates answer 403 of their own where bob is no admin.
			if got := send(org); got == http.StatusForbidden && none != http.StatusForbidden && org != "bob" {
				t.Errorf("%s under %s: %d, with no selection %d", name, org, got, none)
			}
		}
		if own := send("bob"); own != none {
			t.Errorf("%s under the caller's own org: %d, with no selection %d", name, own, none)
		}
	}
}

// selectionNotWritten are the write routes that read the selected org and write
// nothing under it, each with why.
var selectionNotWritten = map[string]string{
	"ChatCompletions":     "inference: the org chooses the provider; the money is billingOrg's",
	"AnthropicMessages":   "inference",
	"Responses":           "inference",
	"Embeddings":          "inference",
	"Rerank":              "inference",
	"Decisions":           "inference",
	"AudioMedia":          "inference",
	"AudioSpeech":         "inference",
	"AudioTranscriptions": "inference",
	"ImagesGenerations":   "inference",
	"ThreeDGenerations":   "inference",
	"VideosGenerations":   "inference",
	"SearchThreadChunks":  "a read sent as a POST",
}

// Every write route that reads the selected org asks whether the caller may act
// in the org they named, so a new one cannot miss it.
func TestEveryWriteUnderASelectionAsks(t *testing.T) {
	routes := map[string]bool{}
	files, err := filepath.Glob("../routers/*.go")
	if err != nil {
		t.Fatal(err)
	}
	named := regexp.MustCompile(`\b(?:POST|PUT|DELETE|PATCH|\*)"?:\s*"?(\w+)`)
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		for _, m := range named.FindAllStringSubmatch(string(src), -1) {
			routes[m[1]] = true
		}
	}

	set := token.NewFileSet()
	bodies := map[string]string{}
	own, _ := filepath.Glob("*.go")
	for _, f := range own {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(set, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range parsed.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv != nil && fn.Body != nil {
				var b strings.Builder
				_ = printer.Fprint(&b, set, fn.Body)
				bodies[fn.Name.Name] = b.String()
			}
		}
	}
	reads := regexp.MustCompile(`\.(GetOrg|requireThreadCaller|requireMemoryIdentity|requireConnectionOrg)\b|\baddRecord\w*\(c\b`)
	asks := regexp.MustCompile(`\.(requireSelection|requireThreadWriter|requireMemoryWriter|requireConnectionAdmin|authorizeThread)\b`)
	found := 0
	for route := range routes {
		body, ok := bodies[route]
		if !ok || asks.MatchString(body) {
			found++
			continue
		}
		if reads.MatchString(body) && selectionNotWritten[route] == "" {
			t.Errorf("%s writes and reads the selected org without asking requireSelection", route)
		}
	}
	if found < 20 {
		t.Fatalf("only %d write routes seen to ask; the route table was not read", found)
	}
}

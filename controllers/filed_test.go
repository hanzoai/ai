package controllers

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	iam "hanzo.ai/ai/internal/iam"
	"hanzo.ai/ai/object"
)

// namesakes files, for each organization that has a sam, one task, scale and video, and
// one of each that names no organization.
func namesakes(t *testing.T) {
	t.Helper()
	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())
	restore, err := object.UseMemoryDB(dsn, &object.Task{}, &object.Scale{}, &object.Video{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restore)
	for name, org := range map[string]string{"theirs": "globex", "unsaid": ""} {
		for what, err := range map[string]error{
			"task":  second(object.AddTask(&object.Task{Owner: "sam", Name: name, Organization: org, DisplayName: "secret"})),
			"scale": second(object.AddScale(&object.Scale{Owner: "sam", Name: name, Organization: org, Text: "secret"})),
			"video": second(object.AddVideo(&object.Video{Owner: "sam", Name: name, Organization: org, DisplayName: "secret", State: "Draft"})),
		} {
			if err != nil {
				t.Fatalf("seed %s %s: %v", name, what, err)
			}
		}
	}
}

type door struct {
	path string
	do   func(*ApiController)
}

var (
	filedLists = map[string]door{
		"tasks": {"/v1/ai/tasks", (*ApiController).GetTasks}, "scales": {"/v1/ai/scales", (*ApiController).GetScales}, "videos": {"/v1/ai/videos", (*ApiController).GetVideos},
	}
	filedReads = map[string]door{
		"task": {"/v1/ai/tasks", (*ApiController).GetTask}, "scale": {"/v1/ai/scales", (*ApiController).GetScale}, "video": {"/v1/ai/videos", (*ApiController).GetVideo},
	}
	filedWrites = map[string]door{
		"update task": {"/v1/ai/tasks", (*ApiController).UpdateTask}, "delete task": {"/v1/ai/tasks", (*ApiController).DeleteTask}, "analyze task": {"/v1/ai/tasks", (*ApiController).AnalyzeTask},
		"update scale": {"/v1/ai/scales", (*ApiController).UpdateScale}, "delete scale": {"/v1/ai/scales", (*ApiController).DeleteScale},
		"update video": {"/v1/ai/videos", (*ApiController).UpdateVideo}, "delete video": {"/v1/ai/videos", (*ApiController).DeleteVideo},
	}
)

// rows reads the stored rows as text, whoever they belong to.
func rows(t *testing.T, name string) string {
	t.Helper()
	task, err := object.GetTask("sam/" + name)
	if err != nil {
		t.Fatal(err)
	}
	scale, err := object.GetScale("sam/" + name)
	if err != nil {
		t.Fatal(err)
	}
	video, err := object.GetVideo("sam/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%+v\n%+v\n%+v", task, scale, video)
}

// TestANamesakeHoldsNothing: a name repeats across organizations, so a sam at acme,
// even one who administers it, neither sees nor changes what globex's sam filed, nor
// a row that does not say whose it is.
func TestANamesakeHoldsNothing(t *testing.T) {
	forcePreviewOn(t)
	namesakes(t)
	for _, sam := range []iam.User{{Owner: "acme", Name: "sam"}, {Owner: "acme", Name: "sam", IsAdmin: true}} {
		for name, list := range filedLists {
			for _, page := range []string{"", "?pageSize=10&p=1"} {
				c := signed(t, sam, http.MethodGet, list.path+page, "")
				list.do(c)
				if said := sent(c); strings.Contains(said, "secret") || strings.Contains(said, "sam/") {
					t.Errorf("%s%s: acme's sam (admin %v) was told %s", name, page, sam.IsAdmin, said)
				}
			}
		}
		for _, row := range []string{"theirs", "unsaid"} {
			for name, read := range filedReads {
				c := signed(t, sam, http.MethodGet, read.path+"?id=sam/"+row, "")
				read.do(c)
				if said := sent(c); strings.Contains(said, "secret") {
					t.Errorf("%s %s: acme's sam (admin %v) was told %s", name, row, sam.IsAdmin, said)
				}
			}
			before := rows(t, row)
			for name, write := range filedWrites {
				body := fmt.Sprintf(`{"owner":"sam","name":%q,"organization":"acme","displayName":"forged","text":"forged","state":"Draft"}`, row)
				write.do(signed(t, sam, http.MethodPost, write.path+"?id=sam/"+row, body))
				if after := rows(t, row); after != before {
					t.Fatalf("%s: acme's sam (admin %v) changed %s\n before %s\n after  %s", name, sam.IsAdmin, row, before, after)
				}
			}
		}
	}
}

// TestAPersonHoldsTheirOwn: globex's sam sees and changes their own rows, the SuperAdmin
// sees every row, and an edit cannot move a row to another organization.
func TestAPersonHoldsTheirOwn(t *testing.T) {
	forcePreviewOn(t)
	host(t)
	namesakes(t)
	sam := iam.User{Owner: "globex", Name: "sam"}
	root := iam.User{Owner: "admin", Name: "z"}
	for name, list := range filedLists {
		for _, page := range []string{"", "?pageSize=10&p=1"} {
			c := signed(t, sam, http.MethodGet, list.path+page, "")
			list.do(c)
			if said := sent(c); !strings.Contains(said, "theirs") || strings.Contains(said, "unsaid") {
				t.Errorf("%s%s: globex's sam was told %s", name, page, said)
			}
			c = signed(t, root, http.MethodGet, list.path+page, "")
			c.Fiber().Request().Header.Set("X-User-IsAdmin", "true")
			list.do(c)
			if said := sent(c); !strings.Contains(said, "theirs") || !strings.Contains(said, "unsaid") {
				t.Errorf("%s%s: the SuperAdmin was told %s", name, page, said)
			}
		}
	}
	for _, name := range []string{"update task", "update scale", "update video"} {
		body := `{"organization":"acme","displayName":"renamed","text":"renamed","state":"Draft"}`
		c := signed(t, sam, http.MethodPost, filedWrites[name].path+"?id=sam/theirs", body)
		filedWrites[name].do(c)
		if said := sent(c); !strings.Contains(said, `"ok"`) {
			t.Errorf("%s: globex's sam was refused their own: %s", name, said)
		}
	}
	if held := rows(t, "theirs"); strings.Contains(held, "acme") || strings.Count(held, "renamed") < 3 {
		t.Errorf("an edit moved a row or did not land: %s", held)
	}
	for _, name := range []string{"delete task", "delete scale", "delete video"} {
		filedWrites[name].do(signed(t, sam, http.MethodPost, filedWrites[name].path, `{"name":"theirs"}`))
	}
	if held := rows(t, "theirs"); held != "<nil>\n<nil>\n<nil>" {
		t.Errorf("globex's sam could not delete their own: %s", held)
	}
}

// TestWhatIsFiledSaysWhose: the row is stamped from the caller, not from the body.
func TestWhatIsFiledSaysWhose(t *testing.T) {
	forcePreviewOn(t)
	namesakes(t)
	sam := iam.User{Owner: "acme", Name: "sam"}
	body := `{"owner":"x","organization":"globex","name":"mine"}`
	signed(t, sam, http.MethodPost, "/v1/ai/tasks", body).AddTask()
	signed(t, sam, http.MethodPost, "/v1/ai/scales", body).AddScale()
	signed(t, sam, http.MethodPost, "/v1/ai/videos", body).AddVideo()
	if held := rows(t, "mine"); strings.Count(held, "Organization:acme") != 3 {
		t.Errorf("filed as %s", held)
	}
}

// TestATaskIsMarkedAgainstAScaleItMayRead: a task names its scale by id, so the scale is
// asked whether it serves that task; only the platform admin's scales are shared.
func TestATaskIsMarkedAgainstAScaleItMayRead(t *testing.T) {
	namesakes(t)
	for _, s := range []*object.Scale{
		{Owner: "admin", Name: "offered", Organization: "admin", Text: "for all"},
		{Owner: "admin", Name: "impostor", Organization: "acme", Text: "not for all"},
	} {
		if _, err := object.AddScale(s); err != nil {
			t.Fatal(err)
		}
	}
	mine := object.Task{Owner: "sam", Organization: "acme"}
	hers := object.Task{Owner: "sam", Organization: "globex"}
	for _, want := range []struct {
		task  object.Task
		scale string
		text  string
	}{
		{mine, "admin/offered", "for all"}, {mine, "sam/theirs", ""}, {hers, "sam/theirs", "secret"}, {hers, "admin/impostor", ""},
	} {
		want.task.Scale = want.scale
		if got, err := object.GetTaskEffectiveScale(&want.task); err != nil || got != want.text {
			t.Errorf("%s's sam against %s: %q (%v), want %q", want.task.Organization, want.scale, got, err, want.text)
		}
	}
	shown, err := object.GetPublicScales()
	if err != nil || len(shown) != 1 || shown[0].Name != "offered" {
		t.Errorf("the shared scales are %v (%v), want the platform's one", shown, err)
	}
}

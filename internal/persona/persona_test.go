package persona

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/bukahou/haro/internal/brain"
)

func TestLoadCatalogFromRepo(t *testing.T) {
	personas, err := LoadCatalog(filepath.Join("..", "..", "assets", "personas"))
	if err != nil {
		t.Fatal(err)
	}
	if len(personas) != 2 || personas[0].ID != "buddy" || personas[1].ID != "gentle" {
		t.Fatalf("应按文件名顺序读到仓库里的两个示例性格：%+v", personas)
	}
	if personas[0].DefaultEmotion != brain.EmotionTease || personas[1].DefaultEmotion != brain.EmotionGentle {
		t.Errorf("默认语气不对：%q / %q", personas[0].DefaultEmotion, personas[1].DefaultEmotion)
	}
}

func TestLoadCatalogRejectsBadFiles(t *testing.T) {
	write := func(dir, name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	write(dir, "a.json", `{"id":"a","name":"甲","prompt":"x","default_emotion":"angry"}`)
	if _, err := LoadCatalog(dir); err == nil {
		t.Error("不认识的情绪应报错")
	}
	dir = t.TempDir()
	write(dir, "a.json", `{"id":"a","name":"甲","prompt":"x"}`)
	write(dir, "b.json", `{"id":"a","name":"乙","prompt":"y"}`)
	if _, err := LoadCatalog(dir); err == nil {
		t.Error("ID 重复应报错")
	}
	if _, err := LoadCatalog(t.TempDir()); err == nil {
		t.Error("空目录应报错")
	}
}

// accountOf：冒号前面的是账号；没有冒号的都是管理员家。
func accountOf(person string) string {
	account, _, separate := strings.Cut(person, ":")
	if !separate {
		return ""
	}
	return account
}

// 每个账号各记各的，互不影响；以前全服务端共用的那个文件归管理员家（旧版读的也是它），别的账号从没记过开始；彻底删一个账号时只删它的。
func TestFileState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "persona")
	state := NewFileState(path, accountOf)
	remembered := func(person, want string) {
		t.Helper()
		if id, err := state.LoadPersona(person); err != nil || id != want {
			t.Errorf("%s 记的是 %q，应是 %q（%v）", person, id, want, err)
		}
	}
	remembered("主人", "")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("gentle\n"), 0o600); err != nil { // 以前共用的
		t.Fatal(err)
	}
	remembered("主人", "gentle")
	remembered("a1:owner", "")
	if err := state.SavePersona("a1:owner", "buddy"); err != nil {
		t.Fatal(err)
	}
	remembered("a1:guest", "buddy")
	remembered("a2:owner", "")
	if data, err := os.ReadFile(path); err != nil || string(data) != "gentle\n" {
		t.Errorf("别的账号换了性格，管理员家的不变：%q %v", data, err)
	}
	for _, person := range []string{"a1:owner", "a1:guest", "主人"} {
		if err := state.ErasePerson(t.Context(), person); err != nil {
			t.Error(err)
		}
	}
	remembered("a1:owner", "")
	remembered("主人", "gentle")
	if err := state.SavePersona("../x:owner", "buddy"); err == nil {
		t.Error("编号做不了文件名的不写")
	}
}

// 几台终端同时换性格：各写各的临时文件再改名，都不出错，读回的是其中一个完整的编号，不留临时文件。
func TestFileStateConcurrentSaves(t *testing.T) {
	dir := t.TempDir()
	state := NewFileState(filepath.Join(dir, "persona"), accountOf)
	ids := []string{"buddy", "gentle"}
	errs := make(chan error, 64)
	var wg sync.WaitGroup
	for i := range cap(errs) {
		wg.Go(func() { errs <- state.SavePersona("主人", ids[i%len(ids)]) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("同时保存不该出错：%v", err)
		}
	}
	if id, err := state.LoadPersona("主人"); err != nil || !slices.Contains(ids, id) {
		t.Errorf("读回的应是其中一个完整的编号：%q %v", id, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Errorf("只剩状态文件本身，不留临时文件：%v %v", entries, err)
	}
}

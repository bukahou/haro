// Package persona 读取性格档案（assets/personas/*.json），并把每个账号上次选的性格各记在一个小文件里（重启后保持，P-3）。
// 性格的概念与切换逻辑在 brain 包；这里只负责「从哪读、记在哪」。
package persona

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bukahou/haro/internal/brain"
)

// file 是性格档案的文件格式。
type file struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Aliases        []string `json:"aliases"`
	DefaultEmotion string   `json:"default_emotion"` // tease / gentle …；空 = 用声音的 default 录音
	Prompt         string   `json:"prompt"`
}

// LoadCatalog 读取目录下全部 *.json 性格档案（按文件名排序），校验 ID、名字不重复、情绪合法。
func LoadCatalog(dir string) ([]brain.Persona, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("%s 里没有性格档案（*.json）", dir)
	}
	sort.Strings(paths)
	seen := map[string]string{}
	personas := make([]brain.Persona, 0, len(paths))
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		var f file
		if err := json.Unmarshal(data, &f); err != nil {
			return nil, fmt.Errorf("解析性格档案 %s: %w", path, err)
		}
		if f.ID == "" || f.Name == "" || strings.TrimSpace(f.Prompt) == "" {
			return nil, fmt.Errorf("性格档案 %s：id、name、prompt 都必须填", path)
		}
		emotion, err := brain.ParseEmotion(f.DefaultEmotion)
		if err != nil {
			return nil, fmt.Errorf("性格档案 %s：%w", path, err)
		}
		for _, key := range []string{f.ID, f.Name} {
			if other, dup := seen[key]; dup {
				return nil, fmt.Errorf("性格档案 %s 与 %s 重名：%s", path, other, key)
			}
			seen[key] = path
		}
		personas = append(personas, brain.Persona{ID: f.ID, Name: f.Name, Aliases: f.Aliases,
			Prompt: strings.TrimSpace(f.Prompt), DefaultEmotion: emotion})
	}
	return personas, nil
}

// FileState 把每个账号上次选的性格各记在一个文本文件里（内容就是性格的 ID；实现 brain.PersonaState）：管理员家的记在 path，别的账号的记在
// path.accounts/<账号编号>。以前全服务端共用 path 一份：那一份归管理员家，别的账号没自己选过的从默认的开始；退回旧版时旧版照旧读 path。
type FileState struct {
	path      string
	accountOf func(person string) string // 这个人在哪个账号；空 = 管理员家
}

// NewFileState 创建状态文件存储（目录不存在时，第一次保存会自动创建）。
func NewFileState(path string, accountOf func(person string) string) *FileState {
	return &FileState{path: path, accountOf: accountOf}
}

// fileOf 是这个人的账号记在哪个文件。
func (s *FileState) fileOf(person string) (string, error) {
	account := s.accountOf(person)
	if account == "" {
		return s.path, nil
	}
	if account != filepath.Base(account) || !filepath.IsLocal(account) { // 编号要做文件名
		return "", fmt.Errorf("账号编号 %q 做不了文件名", account)
	}
	return filepath.Join(s.path+".accounts", account), nil
}

// LoadPersona 读取这个人的账号记住的性格；没记过时返回 ""。
func (s *FileState) LoadPersona(person string) (string, error) {
	path, err := s.fileOf(person)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return strings.TrimSpace(string(data)), err
}

// ErasePerson 删掉这个人的账号记住的性格（彻底删账号时用）；管理员家的那一份不动。
func (s *FileState) ErasePerson(_ context.Context, person string) error {
	path, err := s.fileOf(person)
	if err != nil || path == s.path {
		return err
	}
	if err := os.Remove(path); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// SavePersona 记住这个人的账号当前的性格：写进同一目录下名字不重复的临时文件、落盘（Sync）后改名替换。几台终端同时换性格时
// 各写各的临时文件，不会互相写坏、改名失败；写到一半断电也不会留下空文件或半个文件。
func (s *FileState) SavePersona(person, id string) error {
	path, err := s.fileOf(person)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	_, err = tmp.WriteString(id + "\n")
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		return errors.Join(err, os.Remove(tmp.Name()))
	}
	return nil
}

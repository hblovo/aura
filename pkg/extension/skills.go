package extension

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// GetContent 在用户显式引用技能时读取其完整指令。
func (s Skill) GetContent() (string, error) { return readTextFile(s.Path, 1<<20) }

func (c *Catalog) loadSkills(dir, prefix string, project bool) error {
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && entry.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		file := filepath.Join(path, "SKILL.md")
		s, err := readSkillHeader(file, prefix)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			if entry.Type()&fs.ModeSymlink != 0 {
				return nil
			}
			return fmt.Errorf("%s: %w", file, err)
		}
		if _, found := c.Skills[s.Name]; !found {
			s.Project = project
			c.Skills[s.Name] = s
		}
		if entry.IsDir() {
			return filepath.SkipDir
		}
		return nil
	})
}

func readSkillHeader(path, prefix string) (Skill, error) {
	f, err := os.Open(path)
	if err != nil {
		return Skill{}, err
	}
	defer f.Close()
	lines := bufio.NewScanner(io.LimitReader(f, 1<<20))
	if !lines.Scan() || strings.TrimPrefix(lines.Text(), "\ufeff") != "---" {
		return Skill{}, errors.New("missing YAML frontmatter")
	}
	var header strings.Builder
	for lines.Scan() {
		if lines.Text() != "---" {
			header.WriteString(lines.Text())
			header.WriteByte('\n')
			continue
		}
		var meta struct{ Name, Description string }
		if err := yaml.Unmarshal([]byte(header.String()), &meta); err != nil {
			return Skill{}, err
		}
		name := cmp.Or(meta.Name, filepath.Base(filepath.Dir(path)))
		description := strings.Join(strings.Fields(meta.Description), " ")
		if !validName.MatchString(name) || description == "" {
			return Skill{}, errors.New("invalid skill name or description")
		}
		return Skill{Name: prefix + name, Description: description, Path: path}, nil
	}
	if err := lines.Err(); err != nil {
		return Skill{}, err
	}
	return Skill{}, errors.New("unclosed YAML frontmatter")
}

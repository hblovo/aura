// Package attachment 保存会话附件快照，并收取 Agent 本轮主动交付的文件。
package attachment

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/hblovo/aura/pkg/defs"
)

const MaxFiles = 4
const MaxFileBytes = 8 << 20
const MaxTotalBytes = 16 << 20

type Upload struct {
	Name string
	Data []byte
}

func validate(files []Upload) error {
	if len(files) > MaxFiles {
		return fmt.Errorf("每条消息最多附 %d 个文件", MaxFiles)
	}
	total := 0
	for _, f := range files {
		if !filepath.IsLocal(f.Name) || filepath.Base(f.Name) != f.Name || strings.ContainsAny(f.Name, "/\\") || !utf8.ValidString(f.Name) || len(f.Name) > 240 || strings.TrimSpace(f.Name) == "" || f.Name == "." || strings.IndexFunc(f.Name, unicode.IsControl) >= 0 {
			return errors.New("附件名称无效")
		}
		total += len(f.Data)
		if len(f.Data) > MaxFileBytes || total > MaxTotalBytes {
			return errors.New("每个附件最多 8 MiB，每条消息合计最多 16 MiB")
		}
	}
	return nil
}

// openDirectory 逐级固定目录句柄并核对身份，避免软链接或并发替换改变附件所属目录。
func openDirectory(dir, relative string, create bool) (*os.Root, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	for _, part := range strings.Split(filepath.ToSlash(relative), "/") {
		if !filepath.IsLocal(part) || part == "." {
			root.Close()
			return nil, errors.New("附件目录无效")
		}
		if create {
			err = root.Mkdir(part, 0700)
			if err != nil && !errors.Is(err, fs.ErrExist) {
				root.Close()
				return nil, err
			}
		}
		before, err := root.Lstat(part)
		if err != nil {
			root.Close()
			return nil, err
		}
		if !before.IsDir() {
			root.Close()
			return nil, errors.New("附件目录无效")
		}
		next, err := root.OpenRoot(part)
		root.Close()
		if err != nil {
			return nil, err
		}
		after, err := next.Stat(".")
		if err != nil || !os.SameFile(before, after) {
			next.Close()
			return nil, errors.New("附件目录已变化")
		}
		root = next
	}
	return root, nil
}
func Save(dir string, conv defs.ConversationID, files []Upload) ([]defs.Attachment, error) {
	if len(files) == 0 {
		return nil, nil
	}
	if err := validate(files); err != nil {
		return nil, err
	}
	root, err := openDirectory(dir, filepath.Join(".aura", "conversations", string(conv), "attachments"), true)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var out []defs.Attachment
	for _, f := range files {
		digest := sha256.Sum256(f.Data)
		a := defs.Attachment{ID: defs.NewID("file"), Name: f.Name, Size: len(f.Data), MediaType: http.DetectContentType(f.Data), SHA256: hex.EncodeToString(digest[:])}
		if err = root.Mkdir(a.ID, 0700); err != nil {
			Remove(dir, conv, out)
			return nil, err
		}
		out = append(out, a)
		dst, err := root.OpenFile(filepath.Join(a.ID, a.Name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err == nil {
			_, err = dst.Write(f.Data)
			err = errors.Join(err, dst.Close())
		}
		if err != nil {
			Remove(dir, conv, out)
			return nil, err
		}
	}
	return out, nil
}

func Remove(dir string, conv defs.ConversationID, files []defs.Attachment) {
	if len(files) == 0 {
		return
	}
	root, err := openDirectory(dir, filepath.Join(".aura", "conversations", string(conv), "attachments"), false)
	if err != nil {
		return
	}
	defer root.Close()
	for _, a := range files {
		_ = root.RemoveAll(a.ID)
	}
}

func readRegular(root *os.Root, name string) ([]byte, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > MaxFileBytes {
		return nil, errors.New("附件必须是 8 MiB 以内的普通文件")
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxFileBytes+1))
	if len(data) > MaxFileBytes {
		return nil, errors.New("附件过大")
	}
	return data, err
}
func Read(dir string, conv defs.ConversationID, a defs.Attachment) ([]byte, error) {
	root, err := openDirectory(dir, filepath.Dir(a.Path(conv)), false)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	data, err := readRegular(root, a.Name)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != a.SHA256 {
		return nil, errors.New("附件内容已改变")
	}
	return data, nil
}

func ExportDirectory(conv defs.ConversationID, turn defs.TurnID) string {
	return filepath.Join(".aura", "conversations", string(conv), "exports", string(turn))
}

// Collect 只收取本轮交付目录下的普通文件。
func Collect(dir string, conv defs.ConversationID, turn defs.TurnID) ([]defs.Attachment, error) {
	folder, err := openDirectory(dir, ExportDirectory(conv, turn), false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer folder.Close()
	entries, err := fs.ReadDir(folder.FS(), ".")
	if err != nil {
		return nil, err
	}
	if len(entries) > MaxFiles {
		return nil, errors.New("一次最多交付 4 个文件")
	}
	var files []Upload
	for _, entry := range entries {
		data, err := readRegular(folder, entry.Name())
		if err != nil {
			return nil, err
		}
		files = append(files, Upload{Name: entry.Name(), Data: data})
		if err := validate(files); err != nil {
			return nil, err
		}
	}
	return Save(dir, conv, files)
}

func GetImages(dir string, conv defs.ConversationID, files []defs.Attachment) ([]defs.InputImage, error) {
	var images []defs.InputImage
	for _, f := range files {
		if !f.IsImage() {
			continue
		}
		data, err := Read(dir, conv, f)
		if err != nil {
			return nil, err
		}
		images = append(images, defs.InputImage{MediaType: f.MediaType, Data: base64.StdEncoding.EncodeToString(data)})
	}
	return images, nil
}

// DeleteConversationFiles 同时清理上传快照和交付目录，适用于日志单独存放的 Runtime。
func DeleteConversationFiles(dir string, conv defs.ConversationID) error {
	root, err := openDirectory(dir, filepath.Join(".aura", "conversations", string(conv)), false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	return errors.Join(root.RemoveAll("attachments"), root.RemoveAll("exports"))
}

package fs

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
)

var ErrNotDirectory = errors.New("请选择文件夹进行大小统计")

// SizeStats 统计普通文件的逻辑大小,Dirs 不包含所选文件夹本身。
type SizeStats struct {
	Size  int64 `json:"size"`
	Files int64 `json:"files"`
	Dirs  int64 `json:"dirs"`
}

// DirectorySize 包含隐藏文件,不跟随子项中的符号链接,也不计特殊文件。
// 任何读取失败都会返回错误,避免把不完整的结果当成总大小。
func (s *Service) DirectorySize(ctx context.Context, dir string) (*SizeStats, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	abs, err := s.Resolve(dir)
	if err != nil {
		return nil, err
	}
	// 所选目录本身(或其父目录)可能是链接,先解析并校验实际目标的边界。
	root, err := filepath.EvalSymlinks(s.Root)
	if err != nil {
		return nil, err
	}
	abs, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	if !within(abs, root) {
		return nil, ErrForbidden
	}
	out := &SizeStats{}
	err = filepath.WalkDir(abs, func(path string, entry fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		if path == abs {
			if !entry.IsDir() {
				return ErrNotDirectory
			}
			return nil
		}
		if entry.IsDir() {
			out.Dirs++
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			out.Size += info.Size()
			out.Files++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, ctx.Err()
}

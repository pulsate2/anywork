// Package settings stores runtime preferences shared by all browsers.
package settings

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"strings"
)

const runtimeKey = "runtime.config"

type Config struct {
	StartupCommand string            `json:"startupCommand"`
	TerminalEnv    map[string]string `json:"terminalEnv"`
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (c Config) Validate() error {
	if len(c.StartupCommand) > 64*1024 || strings.ContainsRune(c.StartupCommand, 0) {
		return fmt.Errorf("启动命令不能包含空字符，且不能超过 64 KB")
	}
	if len(c.TerminalEnv) > 256 {
		return fmt.Errorf("终端环境变量不能超过 256 个")
	}
	seen := make(map[string]bool)
	size := 0
	for key, value := range c.TerminalEnv {
		if !envName.MatchString(key) {
			return fmt.Errorf("环境变量名 %q 无效：只能包含字母、数字、下划线，且不能以数字开头", key)
		}
		if strings.ContainsRune(value, 0) {
			return fmt.Errorf("环境变量 %s 的值不能包含空字符", key)
		}
		if strings.EqualFold(key, "TERM") && value != "xterm" {
			return fmt.Errorf("TERM 固定为 xterm，请移除此项或将值设为 xterm")
		}
		normalized := key
		if runtime.GOOS == "windows" {
			normalized = strings.ToUpper(key)
		}
		if seen[normalized] {
			return fmt.Errorf("环境变量 %s 重复（Windows 不区分大小写）", key)
		}
		seen[normalized] = true
		size += len(key) + len(value) + 2
	}
	if size > 128*1024 {
		return fmt.Errorf("终端环境变量总大小不能超过 128 KB")
	}
	return nil
}

type Store struct{ db *sql.DB }

func NewStore(db *sql.DB) *Store { return &Store{db: db} }

func (s *Store) Load(ctx context.Context) (Config, error) {
	c := Config{TerminalEnv: map[string]string{}}
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key=$1`, runtimeKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return c, err
	}
	if c.TerminalEnv == nil {
		c.TerminalEnv = map[string]string{}
	}
	return c, c.Validate()
}

func (s *Store) Save(ctx context.Context, c Config) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if c.TerminalEnv == nil {
		c.TerminalEnv = map[string]string{}
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO settings(key,value) VALUES($1,$2) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, runtimeKey, string(raw))
	return err
}

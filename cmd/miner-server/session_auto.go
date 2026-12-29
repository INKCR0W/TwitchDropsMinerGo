package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"

	"twitchdropsminergo/internal/auth"
	"twitchdropsminergo/internal/runtime"
)

type sessionImporter interface {
	ImportSession(context.Context, auth.Session) error
}

type portableAuthState struct {
	*auth.State
	mu          auth.ContextMutex
	sessionFile string
	logger      *slog.Logger
}

func (s *portableAuthState) Validate(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.mu.Lock(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	err := s.State.Validate(ctx)
	if !errors.Is(err, auth.ErrLoginRequired) {
		return err
	}
	previousUserID := s.SavedUserID()
	imported, importErr := importDefaultSession(ctx, s.sessionFile, s.State, s.logger)
	if importErr != nil {
		importErr = &sessionFileError{path: s.sessionFile, err: importErr}
		if ctx.Err() != nil || canRetryImport(importErr) {
			return importErr
		}
		return fmt.Errorf("%w；%w", err, importErr)
	}
	if !imported {
		return err
	}
	if userID := s.Snapshot().UserID; previousUserID != 0 && previousUserID != userID {
		s.logger.Warn("自动导入的会话属于另一个账号，已改用该账号", "previous_user_id", previousUserID, "user_id", userID)
	} else {
		s.logger.Info("已自动导入 Android 登录会话", "user_id", userID)
	}
	return s.State.Validate(ctx)
}

// canRetryImport 判断导入失败后能否用同一登录重试，不需要用户重新登录
func canRetryImport(err error) bool {
	return errors.Is(err, auth.ErrValidateUnavailable) || errors.Is(err, auth.ErrLoginNotSaved)
}

func (s *portableAuthState) HeadersProvider(options auth.HeadersOptions) func(context.Context) (http.Header, error) {
	return func(ctx context.Context) (http.Header, error) {
		if err := s.Validate(ctx); err != nil {
			return nil, err
		}
		return s.Headers(options), nil
	}
}

// sessionFileError 说明默认位置的会话文件为什么没能用来登录
type sessionFileError struct {
	path string
	err  error
}

func (e *sessionFileError) Error() string {
	return fmt.Sprintf("会话文件 %s 导入失败，文件已保留: %v", e.path, e.err)
}

func (e *sessionFileError) Unwrap() error { return e.err }

func importDefaultSession(ctx context.Context, path string, importer sessionImporter, logger *slog.Logger) (bool, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	lock, err := runtime.AcquireSessionLock(ctx, path)
	if err != nil {
		return false, err
	}
	defer func() {
		if err := lock.Close(); err != nil {
			logger.Warn("释放会话文件锁失败", "error", err)
		}
	}()
	file, err := readSessionFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := importer.ImportSession(ctx, file.Session); err != nil {
		return false, err
	}
	settleDefaultSession(logger, path, file.info)
	return true, nil
}

type sessionFile struct {
	auth.Session
	info os.FileInfo
}

func readSessionFile(path string) (sessionFile, error) {
	file, err := os.Open(path)
	if err != nil {
		return sessionFile{}, err
	}
	info, statErr := file.Stat()
	session, readErr := auth.ReadSession(file)
	return sessionFile{Session: session, info: info}, errors.Join(statErr, readErr, file.Close())
}

// settleDefaultSession 在登录保存后处理默认位置的会话文件：移除刚导入的那一份，其余的只提示用户
// 导入期间文件可能被外部上传替换，保留新文件以免误删
func settleDefaultSession(logger *slog.Logger, path string, imported os.FileInfo) {
	current, err := os.Stat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		logger.Warn("检查默认位置的会话文件失败", "error", err)
	case !os.SameFile(imported, current) || imported.Size() != current.Size() || !imported.ModTime().Equal(current.ModTime()):
		logger.Warn("默认位置还有会话文件，当前登录失效后会被自动使用，不需要时请删除", "path", path)
	default:
		if err := os.Remove(path); err != nil {
			logger.Warn("移除已导入的会话文件失败", "error", err)
		}
	}
}

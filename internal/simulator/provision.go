package simulator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"
)

// Демо-пользователи, которых создаёт -provision (только для показа).
const (
	DemoTeacherLogin    = "teacher"
	DemoTeacherPassword = "teacher123"
	DemoStudentLogin    = "student"
	DemoStudentPassword = "student123"
)

func loadTokens(path string, into map[string]string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, &into)
}

func saveTokens(path string, tokens map[string]string) error {
	data, err := json.MarshalIndent(tokens, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

type apiClient struct {
	base  string
	token string
	http  *http.Client
}

// do выполняет запрос к REST API сервера; out может быть nil.
func (c *apiClient) do(ctx context.Context, method, path string, body, out any) (int, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return 0, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode >= 400 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		return resp.StatusCode, fmt.Errorf("%s %s: %d %s", method, path, resp.StatusCode, e.Error)
	}
	if out != nil && len(data) > 0 {
		return resp.StatusCode, json.Unmarshal(data, out)
	}
	return resp.StatusCode, nil
}

// provision ждёт сервер, входит как ENGINEER и регистрирует теплицы.
// Теплицы с уже известным токеном не трогает; у зарегистрированных без токена — меняет токен.
func provision(ctx context.Context, cfg Config, log *slog.Logger, known map[string]string) (map[string]string, error) {
	c := &apiClient{base: strings.TrimRight(cfg.ServerURL, "/"), http: &http.Client{Timeout: 10 * time.Second}}

	deadline := time.Now().Add(60 * time.Second)
	for {
		_, err := c.do(ctx, "GET", "/api/health", nil, nil)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("сервер %s недоступен: %w", c.base, err)
		}
		log.Info("жду центральный сервер…", "url", c.base)
		sleep(ctx, time.Second)
	}

	if cfg.AdminPassword == "" {
		return nil, errors.New("для -provision нужен SIM_ADMIN_PASSWORD (пароль ENGINEER)")
	}
	var login struct {
		Token string `json:"token"`
	}
	if _, err := c.do(ctx, "POST", "/api/auth/login",
		map[string]string{"login": cfg.AdminLogin, "password": cfg.AdminPassword}, &login); err != nil {
		return nil, fmt.Errorf("вход под %s: %w", cfg.AdminLogin, err)
	}
	c.token = login.Token

	tokens := map[string]string{}
	for i := 0; i < cfg.Count; i++ {
		uid := uidFor(cfg.UIDPrefix, i)
		var resp struct {
			Token string `json:"device_token"`
		}
		code, err := c.do(ctx, "POST", "/api/devices", map[string]string{"uid": uid, "name": fmt.Sprintf("Теплица %d", i+1)}, &resp)
		switch {
		case err == nil:
			log.Info("теплица зарегистрирована", "uid", uid)
		case code == http.StatusConflict && known[uid] != "":
			resp.Token = known[uid]
		case code == http.StatusConflict:
			if _, err := c.do(ctx, "POST", "/api/devices/"+uid+"/token", nil, &resp); err != nil {
				return nil, err
			}
			log.Info("теплица уже была зарегистрирована, токен обновлён", "uid", uid)
		default:
			return nil, err
		}
		tokens[uid] = resp.Token
	}
	if cfg.TokensFile != "" {
		if err := saveTokens(cfg.TokensFile, tokens); err != nil {
			log.Warn("не удалось сохранить токены", "file", cfg.TokensFile, "err", err)
		}
	}
	if cfg.DemoUsers {
		if err := demoUsers(ctx, c, log, uidFor(cfg.UIDPrefix, 0)); err != nil {
			log.Warn("демо-пользователи не созданы", "err", err)
		}
	}
	return tokens, nil
}

// demoUsers создаёт преподавателя и студента для показа; студенту назначается первая теплица.
func demoUsers(ctx context.Context, c *apiClient, log *slog.Logger, studentUID string) error {
	create := func(login, password, role, name string) error {
		code, err := c.do(ctx, "POST", "/api/users", map[string]string{
			"login": login, "password": password, "role": role, "full_name": name,
		}, nil)
		if err != nil && code != http.StatusConflict {
			return err
		}
		if err == nil {
			log.Info("создан демо-пользователь", "login", login, "role", role)
		}
		return nil
	}
	if err := create(DemoTeacherLogin, DemoTeacherPassword, "TEACHER", "Демо-преподаватель"); err != nil {
		return err
	}
	if err := create(DemoStudentLogin, DemoStudentPassword, "STUDENT", "Демо-студент"); err != nil {
		return err
	}
	var users []struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
	}
	if _, err := c.do(ctx, "GET", "/api/users", nil, &users); err != nil {
		return err
	}
	for _, u := range users {
		if u.Login == DemoStudentLogin {
			_, err := c.do(ctx, "PUT", "/api/greenhouses/"+studentUID+"/assignment", map[string]any{"user_id": u.ID}, nil)
			return err
		}
	}
	return nil
}

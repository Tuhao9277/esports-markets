package admin

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"

	"esm/exchange/pkg/ports"
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": msg}})
}

func fail(w http.ResponseWriter, err error) {
	var pe *ports.Error
	switch {
	case errors.As(err, &pe):
		writeErr(w, pe.Status, pe.Code, pe.Message)
	case errors.Is(err, ports.ErrNotFound):
		writeErr(w, 404, "not_found", "没有找到")
	case errors.Is(err, ports.ErrConflict):
		writeErr(w, 409, "conflict", "内容与已有记录不一致")
	case errors.Is(err, ports.ErrUnprocessable):
		writeErr(w, 422, "invalid", err.Error())
	default:
		log.Printf("admin: %v", err)
		writeErr(w, 500, "internal", "服务暂时不可用")
	}
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	if err := dec.Decode(v); err != nil {
		return &ports.Error{Status: 400, Code: "invalid", Message: "请求体不是合法的 JSON"}
	}
	return nil
}

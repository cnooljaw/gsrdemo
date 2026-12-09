package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"mime"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/runtime"
)

//go:embed room_admin.html
var roomAdminPage []byte

func roomAdminHTTP(ingress *gsr.HTTPIngress, rooms []roomAdminRoom) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(roomAdminPage)
	})
	mux.HandleFunc("GET /api/rooms", func(w http.ResponseWriter, _ *http.Request) {
		writeRoomAdminJSON(w, http.StatusOK, rooms)
	})
	mux.HandleFunc("GET /api/rooms/{game}/{room}", func(w http.ResponseWriter, r *http.Request) {
		callRoomAdmin(w, r, ingress, roomAdminStatusCommand)
	})
	mux.HandleFunc("POST /api/rooms/{game}/{room}/{action}", func(w http.ResponseWriter, r *http.Request) {
		mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if mediaType != "application/json" {
			writeRoomAdminJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "请使用 JSON 请求"})
			return
		}
		var request struct {
			Target   string `json:"target"`
			Instance string `json:"instance_id"`
			Revision uint64 `json:"revision,string"`
			Operator string `json:"operator"`
		}
		reader := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		reader.DisallowUnknownFields()
		if err := reader.Decode(&request); err != nil {
			writeRoomAdminJSON(w, http.StatusBadRequest, map[string]string{"error": "请求内容无效"})
			return
		}
		switch r.PathValue("action") {
		case "precheck":
			callRoomAdmin(w, r, ingress, roomAdminPrecheckCommand, request.Target)
		case "switch":
			callRoomAdmin(w, r, ingress, roomAdminSwitchCommand, request.Target, request.Instance, request.Operator, request.Revision)
		default:
			http.NotFound(w, r)
		}
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.Host)
		if host == "" {
			host = r.Host
		}
		if host != "localhost" && !net.ParseIP(host).IsLoopback() {
			http.Error(w, "滚服控制台仅接受本机访问", http.StatusForbidden)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			address, err := url.Parse(origin)
			if err != nil || address.Host != r.Host {
				http.Error(w, "请从控制台页面发起操作", http.StatusForbidden)
				return
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
	})
}

func callRoomAdmin(w http.ResponseWriter, r *http.Request, ingress *gsr.HTTPIngress, command runtime.CommandID, args ...any) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	params := append([]any{r.PathValue("game"), r.PathValue("room")}, args...)
	result, err := ingress.CallName(ctx, roomAdminName, command, params...)
	if err == nil {
		writeRoomAdminJSON(w, http.StatusOK, result)
		return
	}
	status := http.StatusServiceUnavailable
	switch {
	case errors.Is(err, errAdminRoomNotFound):
		status = http.StatusNotFound
	case errors.Is(err, errInvalidOnlineInput):
		status = http.StatusBadRequest
	case errors.Is(err, errRoomDrainPending):
		writeRoomAdminJSON(w, http.StatusConflict, map[string]string{"error": "上一轮排空尚未确认，旧实例租约仍有效"})
		return
	case errors.Is(err, errRoomRouteChanged), errors.Is(err, errRoomTargetChanged), errors.Is(err, errRoomGameMismatch), errors.Is(err, errGameNodeRoomMismatch):
		status = http.StatusConflict
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, runtime.ErrCallTimeout):
		status = http.StatusGatewayTimeout
	}
	writeRoomAdminJSON(w, status, map[string]string{"error": err.Error()})
}

func writeRoomAdminJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

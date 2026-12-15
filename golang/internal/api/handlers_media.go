package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"muse2api/internal/engine"
	"muse2api/internal/thumbnails"
	"muse2api/internal/timing"
)

func (s *Server) imageResponse(req *ImageRequest, res *engine.GenerateResult) (map[string]any, error) {
	sz := "auto"
	if req.Size != nil && *req.Size != "" {
		sz = *req.Size
	}
	item := map[string]any{
		"revised_prompt": req.Prompt,
		"url":            s.mediaURL(res.Filename),
		"size":           sz,
		"kind":           res.Kind,
		"bytes":          res.Size,
	}
	if req.ResponseFormat == "b64_json" {
		fpath := res.Path
		if fpath == "" {
			fpath = filepath.Join(s.Cfg.MediaDir(), res.Filename)
		}
		raw, err := os.ReadFile(fpath)
		if err != nil {
			return nil, err
		}
		item["b64_json"] = base64.StdEncoding.EncodeToString(raw)
		delete(item, "url")
	}
	return map[string]any{
		"created": time.Now().Unix(),
		"data":    []map[string]any{item},
	}, nil
}

func genericUploadMime(m string) bool {
	switch m {
	case "application/octet-stream", "binary/octet-stream",
		"image/jpg", "audio/mp3", "audio/x-wav", "audio/wave",
		"audio/x-m4a", "audio/m4a", "audio/x-flac", "audio/x-aac", "video/x-m4v":
		return true
	}
	return false
}

func (s *Server) queueImageTask(w http.ResponseWriter, r *http.Request, req *ImageRequest, prompt string, refImages []string, idempotencyKey string) {
	if len(idempotencyKey) > 256 {
		WriteError(w, r, http.StatusBadRequest, "Idempotency-Key too long", nil)
		return
	}
	var keyHash string
	if idempotencyKey != "" {
		sum := sha256.Sum256([]byte(idempotencyKey))
		keyHash = hex.EncodeToString(sum[:])
	}
	reqBytes, _ := json.Marshal(map[string]any{
		"request":    req,
		"references": refImages,
	})
	reqSum := sha256.Sum256(reqBytes)
	requestHash := hex.EncodeToString(reqSum[:])

	s.imageTaskMu.Lock()
	tasks := s.Store.AllTasks()
	if keyHash != "" {
		for _, existing := range tasks {
			if existing["image_request_key"] == keyHash {
				s.imageTaskMu.Unlock()
				if existing["image_request_hash"] != requestHash {
					WriteError(w, r, http.StatusConflict, "Idempotency-Key reused with different request", nil)
					return
				}
				prog := 0
				if p := asFloat(existing["progress"]); p > 0 {
					prog = int(p)
				}
				WriteJSON(w, http.StatusAccepted, map[string]any{
					"id":         existing["id"],
					"task_id":    existing["id"],
					"object":     "image.task",
					"status":     existing["status"],
					"progress":   prog,
					"created_at": existing["created_at"],
				})
				return
			}
		}
	}

	activeImg := 0
	for _, t := range tasks {
		if t["kind"] == "image" && (t["status"] == "queued" || t["status"] == "processing") {
			activeImg++
		}
	}
	if activeImg >= 8 {
		s.imageTaskMu.Unlock()
		WriteError(w, r, http.StatusTooManyRequests, "Image queue is full; retry later", nil)
		return
	}

	task := s.Store.CreateTask("image", req.Prompt)
	tid, _ := task["id"].(string)
	var keyVal any
	if keyHash != "" {
		keyVal = keyHash
	}
	s.Store.UpdateTask(tid, map[string]any{
		"api_prompt":         prompt,
		"size":               req.Size,
		"response_format":    req.ResponseFormat,
		"progress":           0,
		"queue_elapsed":      0.0,
		"image_request_key":  keyVal,
		"image_request_hash": requestHash,
	})
	s.imageTaskMu.Unlock()

	timeoutSec := s.Cfg.ImageTimeout
	if req.Timeout != nil && *req.Timeout > 0 {
		timeoutSec = *req.Timeout
	}
	refsCopy := append([]string(nil), refImages...)

	go func() {
		tm := timing.NewTaskTiming(s.Store, tid)
		res, accID, err := s.Runner.RunGeneration(context.Background(), GenerationRequest{
			Prompt:          prompt,
			Kind:            "image",
			Timeout:         time.Duration(timeoutSec) * time.Second,
			ReferenceImages: refsCopy,
			Callbacks: GenerationCallbacks{
				OnProgress: func(p int) { s.Store.UpdateTask(tid, map[string]any{"progress": p}) },
				OnAcquired: func() {
					tm.Acquired()
					s.Store.UpdateTask(tid, map[string]any{"progress": 5})
				},
				OnAccount: tm.Account,
				OnQueue:   tm.Queued,
				OnError:   tm.Error,
			},
		})
		if err != nil {
			upd := tm.Finish()
			upd["status"] = "failed"
			upd["error"] = err.Error()
			s.Store.UpdateTask(tid, upd)
			return
		}
		upd := tm.Finish()
		url := s.mediaURL(res.Filename)
		upd["status"] = "completed"
		upd["progress"] = 100
		upd["account"] = accID
		upd["url"] = url
		upd["result"] = map[string]any{
			"filename": res.Filename,
			"size":     res.Size,
			"kind":     res.Kind,
			"url":      url,
		}
		s.Store.UpdateTask(tid, upd)
	}()

	WriteJSON(w, http.StatusAccepted, map[string]any{
		"id":         tid,
		"task_id":    tid,
		"object":     "image.task",
		"status":     "queued",
		"progress":   0,
		"created_at": task["created_at"],
	})
}

func (s *Server) handleCreateImageTask(w http.ResponseWriter, r *http.Request) {
	var req ImageRequest
	if err := decodeJSON(r, &req); err != nil {
		writeHTTPError(w, r, err)
		return
	}
	req.ApplyDefaults()
	if err := req.Validate(); err != nil {
		writeHTTPError(w, r, err)
		return
	}
	rawRefs, err := ImageReferences(&req)
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}
	refs, err := s.prepareReferenceImages(r.Context(), rawRefs)
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}
	prompt, err := BuildImagePrompt(&req, ReferenceKinds(refs))
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}
	s.queueImageTask(w, r, &req, prompt, refs, r.Header.Get("Idempotency-Key"))
}

func (s *Server) handleGetImageTask(w http.ResponseWriter, r *http.Request) {
	tid := chi.URLParam(r, "task_id")
	task := s.Store.GetTask(tid)
	if task == nil || task["kind"] != "image" {
		WriteError(w, r, http.StatusNotFound, "image task 不存在", nil)
		return
	}
	out := make(map[string]any, len(task)+4)
	for k, v := range task {
		out[k] = v
	}
	if out["status"] == "completed" {
		if resMap, ok := out["result"].(map[string]any); ok {
			pStr, _ := out["prompt"].(string)
			rf, _ := out["response_format"].(string)
			if rf == "" {
				rf = "url"
			}
			var szPtr *string
			if sv, ok := out["size"].(string); ok && sv != "" {
				szPtr = &sv
			}
			imgReq := &ImageRequest{Prompt: pStr, Size: szPtr, ResponseFormat: rf}
			fn, _ := resMap["filename"].(string)
			kd, _ := resMap["kind"].(string)
			sz := int64(asFloat(resMap["size"]))
			resp, err := s.imageResponse(imgReq, &engine.GenerateResult{Filename: fn, Kind: kd, Size: sz})
			if err != nil {
				writeHTTPError(w, r, err)
				return
			}
			for k, v := range resp {
				out[k] = v
			}
		}
	}
	WriteJSON(w, http.StatusOK, out)
}

func (s *Server) handleImagesGenerations(w http.ResponseWriter, r *http.Request) {
	var req ImageRequest
	if err := decodeJSON(r, &req); err != nil {
		writeHTTPError(w, r, err)
		return
	}
	req.ApplyDefaults()
	if err := req.Validate(); err != nil {
		writeHTTPError(w, r, err)
		return
	}
	rawRefs, err := ImageReferences(&req)
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}
	refImages, err := s.prepareReferenceImages(r.Context(), rawRefs)
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}
	prompt, err := BuildImagePrompt(&req, ReferenceKinds(refImages))
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}
	timeoutSec := s.Cfg.ImageTimeout
	if req.Timeout != nil && *req.Timeout > 0 {
		timeoutSec = *req.Timeout
	}
	if req.Async {
		s.queueImageTask(w, r, &req, prompt, refImages, "")
		return
	}
	res, _, err := s.Runner.RunGeneration(r.Context(), GenerationRequest{
		Prompt:          prompt,
		Kind:            "image",
		Timeout:         time.Duration(timeoutSec) * time.Second,
		ReferenceImages: refImages,
	})
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}
	resp, err := s.imageResponse(&req, res)
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, resp)
}

func (s *Server) handleImagesEdits(w http.ResponseWriter, r *http.Request) {
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	var (
		prompt         string
		model          = "muse-image"
		size           *string
		aspectRatio    *string
		responseFormat = "url"
		timeout        *int
		refImageData   []string
		asyncMode      bool
	)

	if strings.Contains(ct, "multipart/form-data") {
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			WriteError(w, r, http.StatusBadRequest, "解析 multipart 表单失败: "+err.Error(), nil)
			return
		}
		if r.MultipartForm != nil {
			defer r.MultipartForm.RemoveAll()
		}
		getFormVal := func(key string) string {
			if r.MultipartForm != nil {
				if vals := r.MultipartForm.Value[key]; len(vals) > 0 {
					return vals[0]
				}
			}
			return r.FormValue(key)
		}
		if r.MultipartForm != nil {
			if vals := r.MultipartForm.Value["async"]; len(vals) > 0 {
				parsedAsync, aerr := parseAsyncBool(vals[0])
				if aerr != nil {
					writeHTTPError(w, r, aerr)
					return
				}
				asyncMode = parsedAsync
			}
		} else if av := r.FormValue("async"); av != "" {
			parsedAsync, aerr := parseAsyncBool(av)
			if aerr != nil {
				writeHTTPError(w, r, aerr)
				return
			}
			asyncMode = parsedAsync
		}
		prompt = getFormVal("prompt")
		if m := getFormVal("model"); m != "" {
			model = m
		}
		if sz := getFormVal("size"); sz != "" {
			size = &sz
		}
		if ar := getFormVal("aspect_ratio"); ar != "" {
			aspectRatio = &ar
		}
		if rf := getFormVal("response_format"); rf != "" {
			responseFormat = rf
		}
		if tv := getFormVal("timeout"); tv != "" {
			if n, err := strconv.Atoi(tv); err == nil {
				timeout = &n
			}
		}

		type formEntry struct {
			name   string
			isFile bool
			text   string
			mime   string
			open   func() (io.ReadCloser, error)
		}
		var entries []formEntry
		for _, field := range []string{"image", "image[]", "video", "audio", "file"} {
			if r.MultipartForm != nil {
				for _, fh := range r.MultipartForm.File[field] {
					header := fh
					ctHdr := strings.ToLower(strings.TrimSpace(strings.Split(header.Header.Get("Content-Type"), ";")[0]))
					entries = append(entries, formEntry{
						name:   field,
						isFile: true,
						mime:   ctHdr,
						open:   func() (io.ReadCloser, error) { return header.Open() },
					})
				}
				for _, tv := range r.MultipartForm.Value[field] {
					entries = append(entries, formEntry{
						name:   field,
						isFile: false,
						text:   tv,
					})
				}
			}
		}
		if len(entries) > engine.MaxReferenceImages {
			WriteError(w, r, http.StatusBadRequest, fmt.Sprintf("参考素材最多 %d 个（当前 %d 个）", engine.MaxReferenceImages, len(entries)), nil)
			return
		}
		totalBytes := 0
		mib := 1024 * 1024
		for idx, ent := range entries {
			if ent.isFile {
				if ent.mime != "" {
					if _, ok := engine.ReferenceMIMEExt[ent.mime]; !ok && !genericUploadMime(ent.mime) {
						WriteError(w, r, http.StatusBadRequest, fmt.Sprintf("%s[%d] 文件类型不受支持（%s）", ent.name, idx, ent.mime), nil)
						return
					}
				}
				rc, err := ent.open()
				if err != nil {
					WriteError(w, r, http.StatusBadRequest, fmt.Sprintf("%s[%d] 读取失败", ent.name, idx), nil)
					return
				}
				data, err := io.ReadAll(io.LimitReader(rc, engine.MaxReferenceImageBytes+1))
				_ = rc.Close()
				if err != nil {
					WriteError(w, r, http.StatusBadRequest, fmt.Sprintf("%s[%d] 读取失败", ent.name, idx), nil)
					return
				}
				if len(data) > engine.MaxReferenceImageBytes {
					WriteError(w, r, http.StatusBadRequest, fmt.Sprintf("%s[%d] 超过 %d MiB 限制", ent.name, idx, engine.MaxReferenceImageBytes/mib), nil)
					return
				}
				totalBytes += len(data)
				if totalBytes > engine.MaxReferenceTotalBytes {
					WriteError(w, r, http.StatusBadRequest, fmt.Sprintf("参考素材总大小超过 %d MiB 限制", engine.MaxReferenceTotalBytes/mib), nil)
					return
				}
				mimeType := ent.mime
				if mimeType == "" {
					mimeType = "application/octet-stream"
				}
				refImageData = append(refImageData, "data:"+mimeType+";base64,"+base64.StdEncoding.EncodeToString(data))
			} else if strings.TrimSpace(ent.text) != "" {
				refImageData = append(refImageData, strings.TrimSpace(ent.text))
			} else {
				WriteError(w, r, http.StatusBadRequest, fmt.Sprintf("%s[%d] 不是有效素材引用", ent.name, idx), nil)
				return
			}
		}
	} else {
		var body map[string]any
		if err := decodeJSON(r, &body); err != nil {
			writeHTTPError(w, r, err)
			return
		}
		if rawAsync, exists := body["async"]; exists {
			parsedAsync, aerr := parseAsyncBool(rawAsync)
			if aerr != nil {
				writeHTTPError(w, r, aerr)
				return
			}
			asyncMode = parsedAsync
		}
		if rawP, exists := body["prompt"]; exists && rawP != nil {
			p, ok := rawP.(string)
			if !ok {
				WriteError(w, r, http.StatusUnprocessableEntity, "prompt must be a string", nil)
				return
			}
			prompt = p
		}
		if m, ok := body["model"].(string); ok && m != "" {
			model = m
		}
		if sz, ok := body["size"].(string); ok && sz != "" {
			size = &sz
		}
		if ar, ok := body["aspect_ratio"].(string); ok && ar != "" {
			aspectRatio = &ar
		}
		if rf, ok := body["response_format"].(string); ok && rf != "" {
			responseFormat = rf
		}
		if rawT, exists := body["timeout"]; exists && rawT != nil {
			switch tv := rawT.(type) {
			case float64:
				if math.Trunc(tv) != tv {
					WriteError(w, r, http.StatusUnprocessableEntity, "timeout must be an integer", nil)
					return
				}
				n := int(tv)
				timeout = &n
			case string:
				if n, err := strconv.Atoi(strings.TrimSpace(tv)); err == nil {
					timeout = &n
				} else {
					WriteError(w, r, http.StatusUnprocessableEntity, "timeout must be an integer", nil)
					return
				}
			default:
				WriteError(w, r, http.StatusUnprocessableEntity, "timeout must be an integer", nil)
				return
			}
		}
		var rawImages []any
		if ri, exists := body["images"]; exists && ri != nil {
			arr, ok := ri.([]any)
			if !ok {
				WriteError(w, r, http.StatusBadRequest, "images 必须是数组", nil)
				return
			}
			rawImages = arr
		}
		extra := map[string][]any{}
		for _, k := range []string{"videos", "audios", "files"} {
			if v, exists := body[k]; exists && v != nil {
				arr, ok := v.([]any)
				if !ok {
					WriteError(w, r, http.StatusBadRequest, fmt.Sprintf("%s 必须是数组", k), nil)
					return
				}
				extra[k] = arr
			}
		}
		legacy := []any{body["reference_image"], body["image_url"], body["image"]}
		var err error
		refImageData, err = ReferenceList(rawImages, legacy, "images", extra)
		if err != nil {
			writeHTTPError(w, r, err)
			return
		}
	}

	if prompt == "" {
		prompt = "参考此图片并进行生图创作"
	}

	imgAnys := make([]any, len(refImageData))
	for i, s := range refImageData {
		imgAnys[i] = s
	}
	reqObj := &ImageRequest{
		Prompt:         prompt,
		Model:          model,
		Size:           size,
		AspectRatio:    aspectRatio,
		ResponseFormat: responseFormat,
		Timeout:        timeout,
		Images:         imgAnys,
		Async:          asyncMode,
	}
	reqObj.ApplyDefaults()
	if err := reqObj.Validate(); err != nil {
		writeHTTPError(w, r, err)
		return
	}

	prepared, err := s.prepareReferenceImages(r.Context(), refImageData)
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}
	fullPrompt, err := BuildImagePrompt(reqObj, ReferenceKinds(prepared))
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}
	genTimeout := s.Cfg.ImageTimeout
	if timeout != nil && *timeout > 0 {
		genTimeout = *timeout
	}
	if reqObj.Async {
		s.queueImageTask(w, r, reqObj, fullPrompt, prepared, "")
		return
	}
	res, _, err := s.Runner.RunGeneration(r.Context(), GenerationRequest{
		Prompt:          fullPrompt,
		Kind:            "image",
		Timeout:         time.Duration(genTimeout) * time.Second,
		ReferenceImages: prepared,
	})
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}
	resp, err := s.imageResponse(reqObj, res)
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, resp)
}

func (s *Server) handleCreateVideo(w http.ResponseWriter, r *http.Request) {
	var req VideoRequest
	if err := decodeJSON(r, &req); err != nil {
		writeHTTPError(w, r, err)
		return
	}
	req.ApplyDefaults()
	rawRefs, err := VideoReferences(&req)
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}
	refImages, err := s.prepareReferenceImages(r.Context(), rawRefs)
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}
	prompt, err := BuildVideoPrompt(&req, ReferenceKinds(refImages))
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}
	timeoutSec := s.Cfg.VideoTimeout
	if req.Timeout != nil && *req.Timeout > 0 {
		timeoutSec = *req.Timeout
	}

	task := s.Store.CreateTask("video", req.Prompt)
	tid, _ := task["id"].(string)
	s.Store.UpdateTask(tid, map[string]any{
		"api_prompt":    prompt,
		"queue_elapsed": 0.0,
		"progress":      10,
	})

	refsCopy := append([]string(nil), refImages...)
	go func() {
		tm := timing.NewTaskTiming(s.Store, tid)
		res, accID, err := s.Runner.RunGeneration(context.Background(), GenerationRequest{
			Prompt:          prompt,
			Kind:            "video",
			Timeout:         time.Duration(timeoutSec) * time.Second,
			ReferenceImages: refsCopy,
			Callbacks: GenerationCallbacks{
				OnProgress: func(p int) { s.Store.UpdateTask(tid, map[string]any{"progress": p}) },
				OnAcquired: func() {
					tm.Acquired()
					s.Store.UpdateTask(tid, map[string]any{"progress": 15})
				},
				OnAccount: tm.Account,
				OnQueue:   tm.Queued,
				OnError:   tm.Error,
			},
		})
		if err != nil {
			upd := tm.Finish()
			upd["status"] = "failed"
			upd["error"] = err.Error()
			s.Store.UpdateTask(tid, upd)
			return
		}
		vurl := s.mediaURL(res.Filename)
		upd := tm.Finish()
		upd["status"] = "completed"
		upd["progress"] = 100
		upd["account"] = accID
		upd["url"] = vurl
		upd["video"] = map[string]any{"url": vurl}
		upd["result"] = map[string]any{
			"url":      vurl,
			"filename": res.Filename,
			"bytes":    res.Size,
			"kind":     res.Kind,
		}
		s.Store.UpdateTask(tid, upd)
	}()

	WriteJSON(w, http.StatusOK, map[string]any{
		"id":         tid,
		"task_id":    tid,
		"object":     "video.task",
		"status":     "queued",
		"progress":   10,
		"created_at": task["created_at"],
	})
}

func (s *Server) handleGetVideo(w http.ResponseWriter, r *http.Request) {
	tid := chi.URLParam(r, "task_id")
	t := s.Store.GetTask(tid)
	if t == nil {
		WriteError(w, r, http.StatusNotFound, "task 不存在", nil)
		return
	}
	out := make(map[string]any, len(t)+2)
	for k, v := range t {
		out[k] = v
	}
	status, _ := out["status"].(string)
	if status == "succeeded" || status == "success" || status == "done" {
		out["status"] = "completed"
		status = "completed"
	}
	if status == "completed" {
		out["progress"] = 100
	} else if status == "processing" {
		p := int(asFloat(out["progress"]))
		if p < 15 {
			p = 15
		}
		out["progress"] = p
	}
	vurl, _ := out["url"].(string)
	if vurl == "" {
		if rm, ok := out["result"].(map[string]any); ok {
			vurl, _ = rm["url"].(string)
		}
	}
	if vurl != "" {
		out["url"] = vurl
		if _, ok := out["video"]; !ok {
			out["video"] = map[string]any{"url": vurl}
		}
	}
	WriteJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetVideoContent(w http.ResponseWriter, r *http.Request) {
	tid := chi.URLParam(r, "task_id")
	t := s.Store.GetTask(tid)
	if t == nil {
		WriteError(w, r, http.StatusNotFound, "task 不存在", nil)
		return
	}
	if kind, _ := t["kind"].(string); kind != "" && kind != "video" {
		WriteError(w, r, http.StatusNotFound, "该任务不是视频任务", nil)
		return
	}
	resMap, _ := t["result"].(map[string]any)
	urlStr, _ := t["url"].(string)
	if urlStr == "" && resMap != nil {
		urlStr, _ = resMap["url"].(string)
	}
	name := ""
	if resMap != nil {
		name, _ = resMap["filename"].(string)
	}
	if name == "" && urlStr != "" {
		name = filepath.Base(strings.SplitN(urlStr, "?", 2)[0])
	}
	name = filepath.Base(name)
	if name == "" || name == "." || name == "/" {
		WriteError(w, r, http.StatusNotFound, "该任务还没有可用的视频文件", nil)
		return
	}
	p := filepath.Join(s.Cfg.MediaDir(), name)
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() {
		WriteError(w, r, http.StatusNotFound, "文件不存在", nil)
		return
	}
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, name))
	w.Header().Set("Cache-Control", "private, no-store")
	http.ServeFile(w, r, p)
}

func (s *Server) handleGetMedia(w http.ResponseWriter, r *http.Request) {
	name, err := decodeURLParam(r, "name")
	if err != nil || strings.Contains(name, "/") || strings.Contains(name, "\\") || strings.Contains(name, "..") {
		WriteError(w, r, http.StatusBadRequest, "非法文件名", nil)
		return
	}
	p := filepath.Join(s.Cfg.MediaDir(), name)
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() {
		WriteError(w, r, http.StatusNotFound, "文件不存在", nil)
		return
	}
	http.ServeFile(w, r, p)
}

func (s *Server) handleGetMediaThumbnail(w http.ResponseWriter, r *http.Request) {
	name, err := decodeURLParam(r, "name")
	if err != nil {
		WriteError(w, r, http.StatusBadRequest, "非法文件名", nil)
		return
	}
	path, err := thumbnails.VideoThumbnail(s.Cfg.MediaDir(), s.Cfg.ThumbnailsDir(), name)
	if err != nil {
		if errors.Is(err, thumbnails.ErrThumbnailUnavail) {
			WriteError(w, r, http.StatusServiceUnavailable, "视频缩略图暂不可用", nil)
			return
		}
		if errors.Is(err, thumbnails.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			WriteError(w, r, http.StatusNotFound, "文件不存在", nil)
			return
		}
		WriteError(w, r, http.StatusBadRequest, err.Error(), nil)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	http.ServeFile(w, r, path)
}

// parseAsyncBool mirrors Pydantic's bool coercion for the ImageRequest.async field.
func parseAsyncBool(v any) (bool, error) {
	switch x := v.(type) {
	case bool:
		return x, nil
	case int:
		if x == 0 {
			return false, nil
		}
		if x == 1 {
			return true, nil
		}
	case float64:
		if x == 0 {
			return false, nil
		}
		if x == 1 {
			return true, nil
		}
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "1", "true", "t", "yes", "y", "on":
			return true, nil
		case "0", "false", "f", "no", "n", "off":
			return false, nil
		}
	}
	return false, NewHTTPError(http.StatusUnprocessableEntity, "async must be a boolean")
}

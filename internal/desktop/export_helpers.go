package desktop

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"cxpalm/internal/attachments"
)

// ProjectHistoryPage projects a canonical snapshot map into a bounded history page.
func ProjectHistoryPage(raw map[string]any, cursor string, offset, limit int, source string, indexOnly, lazy bool) (HistoryPage, error) {
	if offset < 0 || limit < 0 || limit > 20 {
		return HistoryPage{}, errors.New("invalid history page")
	}
	if limit == 0 {
		limit = 20
	}
	if raw == nil {
		raw = map[string]any{"turns": []any{}}
	}
	return historyPageProjection(raw, cursor, offset, limit, source, indexOnly, lazy)
}

func findSnapshotItem(raw map[string]any, turnID, itemID string) (map[string]any, error) {
	if len(turnID) == 0 || len(turnID) > 256 || len(itemID) == 0 || len(itemID) > 256 {
		return nil, errors.New("invalid item identity")
	}
	for index, value := range orderedTurns(raw) {
		turn, ok := value.(map[string]any)
		if !ok {
			continue
		}
		key := fmtID(turn["turnId"])
		if key == "" {
			key = fmtID(turn["id"])
		}
		if key == "" {
			key = fmt.Sprintf("turn-%d", index)
		}
		if key != turnID {
			continue
		}
		for itemIndex, value := range orderedItems(turn["items"]) {
			item, ok := value.(map[string]any)
			if !ok {
				continue
			}
			key := fmtID(item["id"])
			if key == "" {
				key = fmt.Sprintf("%s:%d", item["type"], itemIndex)
			}
			if key == itemID {
				return item, nil
			}
		}
	}
	return nil, errors.New("item no longer available; refresh history")
}

// ProjectItemFromSnapshot resolves a single deferred process/message item from a snapshot map.
func ProjectItemFromSnapshot(raw map[string]any, id, turnID, itemID string) (any, error) {
	item, err := findSnapshotItem(raw, turnID, itemID)
	if err != nil {
		return nil, err
	}
	full := PhoneState(State{ID: id, Snapshot: mustJSON(map[string]any{"turns": []any{map[string]any{"turnId": turnID, "items": []any{item}}}})})
	var projected struct {
		Turns []struct {
			Items []map[string]any `json:"items"`
		} `json:"turns"`
	}
	if json.Unmarshal(full.Snapshot, &projected) != nil || len(projected.Turns) == 0 || len(projected.Turns[0].Items) == 0 {
		return nil, errors.New("item has no displayable content")
	}
	result := projected.Turns[0].Items[0]
	result["id"], result["turn"] = itemID, turnID
	text, _ := result["text"].(string)
	command, _ := result["command"].(string)
	result["bodyRevision"] = bodyRevision(text, command)
	return result, nil
}

// ReadFileFromSnapshot performs the same rooted, size-bounded file read used by Codex chats.
func ReadFileFromSnapshot(ctx context.Context, raw map[string]any, cwd string, extraRoots []string, turnID, itemID, id string) ([]byte, string, error) {
	item, err := findSnapshotItem(raw, turnID, itemID)
	if err != nil {
		return nil, "", err
	}
	source := ""
	for _, ref := range fileReferences(item) {
		if ref.ID == id {
			source = ref.Source
			break
		}
	}
	if source == "" {
		return nil, "", errors.New("file is not referenced by this message")
	}
	if !filepath.IsAbs(source) {
		source = filepath.Join(cwd, source)
	}
	roots := append([]string{cwd}, extraRoots...)
	for _, rootPath := range roots {
		if !filepath.IsAbs(rootPath) {
			continue
		}
		rel, err := filepath.Rel(historyComparisonPath(rootPath), historyComparisonPath(source))
		if err != nil || !filepath.IsLocal(rel) {
			continue
		}
		root, err := os.OpenRoot(rootPath)
		if err != nil {
			continue
		}
		file, err := root.Open(rel)
		root.Close()
		if err != nil {
			continue
		}
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() > attachments.MaxSize {
			file.Close()
			return nil, "", errors.New("file type or size rejected")
		}
		data, err := io.ReadAll(io.LimitReader(file, attachments.MaxSize+1))
		file.Close()
		if err != nil || len(data) > attachments.MaxSize || ctx.Err() != nil {
			return nil, "", errors.New("file read failed")
		}
		return data, filepath.Base(source), nil
	}
	return nil, "", errors.New("file unavailable or outside allowed roots")
}

// ReadImageFromSnapshot performs the same rooted, raster-validated image read used by Codex chats.
func ReadImageFromSnapshot(raw map[string]any, cwd string, extraRoots []string, turnID, itemID, id string) ([]byte, string, error) {
	item, err := findSnapshotItem(raw, turnID, itemID)
	if err != nil {
		return nil, "", err
	}
	source := ""
	for _, ref := range imageReferences(item) {
		if ref.ID == id {
			source = ref.Source
			break
		}
	}
	if source == "" {
		return nil, "", errors.New("image is not referenced by this message")
	}
	var data []byte
	if strings.HasPrefix(source, "data:") {
		comma := strings.IndexByte(source, ',')
		if comma < 0 || !strings.HasSuffix(source[:comma], ";base64") {
			return nil, "", errors.New("unsupported inline image")
		}
		encoded := source[comma+1:]
		if base64.StdEncoding.DecodedLen(len(encoded)) > attachments.MaxSize+4 {
			return nil, "", errors.New("image size rejected")
		}
		data, err = base64.StdEncoding.DecodeString(encoded)
	} else {
		if !filepath.IsAbs(source) {
			source = filepath.Join(cwd, source)
		}
		roots := append([]string{cwd}, extraRoots...)
		var file *os.File
		for _, rootPath := range roots {
			if !filepath.IsAbs(rootPath) {
				continue
			}
			rel, e := filepath.Rel(historyComparisonPath(rootPath), historyComparisonPath(source))
			if e != nil || !filepath.IsLocal(rel) {
				continue
			}
			root, e := os.OpenRoot(rootPath)
			if e != nil {
				continue
			}
			file, e = root.Open(rel)
			root.Close()
			if e != nil {
				file = nil
				continue
			}
			break
		}
		if file == nil {
			return nil, "", errors.New("image unavailable or outside allowed roots")
		}
		defer file.Close()
		info, e := file.Stat()
		if e != nil || !info.Mode().IsRegular() || info.Size() > attachments.MaxSize {
			return nil, "", errors.New("image size rejected")
		}
		data, err = io.ReadAll(io.LimitReader(file, attachments.MaxSize+1))
	}
	if err != nil || len(data) == 0 || len(data) > attachments.MaxSize {
		return nil, "", errors.New("image data unavailable")
	}
	mime := http.DetectContentType(data)
	if mime != "image/png" && mime != "image/jpeg" && mime != "image/gif" && mime != "image/webp" {
		return nil, "", errors.New("unsupported image type")
	}
	if mime == "image/webp" {
		width, height := webpSize(data)
		if width < 1 || height < 1 || int64(width)*int64(height) > 40_000_000 {
			return nil, "", errors.New("image dimensions rejected")
		}
	} else {
		dim, _, e := image.DecodeConfig(bytes.NewReader(data))
		if e != nil || dim.Width < 1 || dim.Height < 1 || int64(dim.Width)*int64(dim.Height) > 40_000_000 {
			return nil, "", errors.New("image dimensions rejected")
		}
	}
	return data, mime, nil
}

// ReadTokenFromSnapshot returns the canonical reply identity token for a snapshot.
func ReadTokenFromSnapshot(raw map[string]any) string {
	return readToken(raw)
}

// LazyPhoneState projects a State with deferred process/tool bodies for streaming.
func LazyPhoneState(s State) State {
	return projectState(s, true)
}

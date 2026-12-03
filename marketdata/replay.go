package marketdata

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
)

// Replay 把一串事件按顺序发给 Hub（不做时间节流，用于测试和离线回放）。
func Replay(h *Hub, events []Event) {
	for _, ev := range events {
		h.Publish(ev)
	}
}

// Recorder 订阅 Hub，把原始事件逐行写入 JSONL 文件（路径以 .gz 结尾则 gzip 压缩）。
// 录制默认关闭，由控制台开关决定是否创建。
type Recorder struct {
	mu     sync.Mutex
	f      *os.File
	gz     *gzip.Writer
	w      *bufio.Writer
	enc    *json.Encoder
	unsub  func()
	closed bool
	n      int64
}

func NewRecorder(h *Hub, path string) (*Recorder, error) { return NewSymbolRecorder(h, "", path) }

// NewSymbolRecorder 只录制某个交易对的事件（状态事件对所有订阅者都会发，所以断线缺口也会被记录）。
func NewSymbolRecorder(h *Hub, symbol, path string) (*Recorder, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	r := &Recorder{f: f}
	var w io.Writer = f
	if strings.HasSuffix(path, ".gz") {
		r.gz = gzip.NewWriter(f)
		w = r.gz
	}
	r.w = bufio.NewWriterSize(w, 64<<10)
	r.enc = json.NewEncoder(r.w)
	r.unsub = h.Subscribe(symbol, r.handle)
	return r, nil
}

func (r *Recorder) handle(ev Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	if err := r.enc.Encode(ev); err == nil {
		r.n++
	}
}

// Count 返回已写入的事件数。
func (r *Recorder) Count() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.n
}

// Close 取消订阅并刷盘。
func (r *Recorder) Close() error {
	r.unsub()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	if err := r.w.Flush(); err != nil {
		return err
	}
	if r.gz != nil {
		if err := r.gz.Close(); err != nil {
			return err
		}
	}
	return r.f.Close()
}

// ReadFile 读取录制文件（.jsonl 或 .jsonl.gz）里的全部事件。
func ReadFile(path string) ([]Event, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var r io.Reader = f
	if strings.HasSuffix(path, ".gz") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		r = gz
	}
	var out []Event
	dec := json.NewDecoder(bufio.NewReaderSize(r, 64<<10))
	for {
		var ev Event
		if err := dec.Decode(&ev); err == io.EOF {
			break
		} else if err != nil {
			return out, fmt.Errorf("读取第 %d 个事件失败: %w", len(out)+1, err)
		}
		out = append(out, ev)
	}
	return out, nil
}

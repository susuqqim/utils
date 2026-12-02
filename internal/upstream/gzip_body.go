package upstream

import (
	"bytes"
	"compress/gzip"
	"io"
	"log"
	"sync"
)

// gzipWriterPool 复用 gzip.Writer：每次 chat 出站都新建会把压缩分配的
// 约 32KB 窗口/散列表打给 GC，压测下是明显的抖动来源。
// 借出后必须 Reset 到目标 writer，归还前 Reset(io.Discard)，
// 否则池里的 writer 会持有调用方 buffer（既阻止 GC 又有并发读写风险）。
var gzipWriterPool = sync.Pool{New: func() any { return gzip.NewWriter(io.Discard) }}

// gzipChatBody 用 sync.Pool 复用 gzip.Writer 压缩出站 chat body。
// 返回 (compressed, true) 成功；(src, false) 表示调用方应回退到未压缩发送。
func gzipChatBody(src []byte) ([]byte, bool) {
	if len(src) == 0 {
		return src, false
	}
	var buf bytes.Buffer
	zw := gzipWriterPool.Get().(*gzip.Writer)
	zw.Reset(&buf)
	_, werr := zw.Write(src)
	cerr := zw.Close()
	if werr != nil || cerr != nil {
		// 压缩失败不能阻断请求：回退明文（上游照样收）。
		log.Printf("WARN: [upstream] gzip chat body: write=%v close=%v len=%d", werr, cerr, len(src))
		zw.Reset(io.Discard)
		gzipWriterPool.Put(zw)
		return src, false
	}
	// 归还前断开对 buf 的引用，池里的 writer 不再持有调用方数据。
	zw.Reset(io.Discard)
	gzipWriterPool.Put(zw)
	// buf 是局部变量且不再复用，Bytes() 的底层数组由调用方独占。
	return buf.Bytes(), true
}

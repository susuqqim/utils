package selfupdate

// Linux 原生二进制自更新路径的专项测试（QA 第一轮，2026-12-06）。
//
// 覆盖 VerifyELF / ReplaceBinary / RollbackBinary / ApplyBinary / MarkFailed /
// Reconcile 收尾 / verifyFile 回读校验，以及 Windows 上 ExecSelf 的行为。
// 所有网络与磁盘都在 t.TempDir / httptest 内，不触碰真实安装目录。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// elfHeader 构造 20 字节 ELF 头（e_ident 16 + e_type 2 + e_machine 2），默认 ET_EXEC(2)。
func elfHeader(class byte, little bool, machine uint16) []byte {
	return elfHeaderWithType(class, little, 2, machine)
}

func elfHeaderWithType(class byte, little bool, etype, machine uint16) []byte {
	h := make([]byte, 20)
	copy(h, []byte{0x7F, 'E', 'L', 'F'})
	h[4] = class // EI_CLASS: 1=32 位, 2=64 位
	if little {
		h[5] = 1 // EI_DATA: little-endian
		binary.LittleEndian.PutUint16(h[16:18], etype)
		binary.LittleEndian.PutUint16(h[18:20], machine)
	} else {
		h[5] = 2 // EI_DATA: big-endian
		binary.BigEndian.PutUint16(h[16:18], etype)
		binary.BigEndian.PutUint16(h[18:20], machine)
	}
	return h
}

// elfForArch 返回指定 goarch 的合法 ELF 头（用于让默认校验路径通过）。
func elfForArch(goarch string) []byte {
	switch goarch {
	case "amd64":
		return elfHeader(2, true, 0x003E)
	case "arm64":
		return elfHeader(2, true, 0x00B7)
	case "386":
		return elfHeader(1, true, 0x0003)
	case "arm":
		return elfHeader(1, true, 0x0028)
	default:
		return elfHeader(2, true, 0x003E)
	}
}

func writeTempFile(t *testing.T, dir, name string, data []byte, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, mode); err != nil {
		t.Fatalf("写入 %s 失败: %v", p, err)
	}
	return p
}

// ---------- VerifyELF ----------

func TestVerifyELF(t *testing.T) {
	dir := t.TempDir()
	mk := func(name string, data []byte) string { return writeTempFile(t, dir, name, data, 0o755) }

	cases := []struct {
		name    string
		path    func() string
		goarch  string
		wantErr bool
	}{
		{"amd64 ok", func() string { return mk("amd64.bin", elfHeader(2, true, 0x3E)) }, "amd64", false},
		{"amd64 pie ok", func() string { return mk("amd64-pie.bin", elfHeaderWithType(2, true, 3, 0x3E)) }, "amd64", false},
		{"arm64 ok", func() string { return mk("arm64.bin", elfHeader(2, true, 0xB7)) }, "arm64", false},
		{"386 ok", func() string { return mk("386.bin", elfHeader(1, true, 0x03)) }, "386", false},
		{"arm ok", func() string { return mk("arm.bin", elfHeader(1, true, 0x28)) }, "arm", false},
		{"et_none rejected", func() string { return mk("et0.bin", elfHeaderWithType(2, true, 0, 0x3E)) }, "amd64", true},
		{"et_rel rejected", func() string { return mk("et1.bin", elfHeaderWithType(2, true, 1, 0x3E)) }, "amd64", true},
		{"et_core rejected", func() string { return mk("et4.bin", elfHeaderWithType(2, true, 4, 0x3E)) }, "amd64", true},
		{"not elf", func() string { return mk("html.bin", []byte("<html>oops</html>xxxxxxxx")) }, "amd64", true},
		{"short", func() string { return mk("short.bin", []byte{0x7F, 'E', 'L'}) }, "amd64", true},
		{"big endian", func() string { return mk("be.bin", elfHeader(2, false, 0x3E)) }, "amd64", true},
		{"wrong class", func() string { return mk("class.bin", elfHeader(1, true, 0x3E)) }, "amd64", true},
		{"wrong machine", func() string { return mk("mach.bin", elfHeader(2, true, 0xB7)) }, "amd64", true},
		{"unsupported arch", func() string { return mk("any.bin", elfHeader(2, true, 0x3E)) }, "mips64", true},
		{"missing file", func() string { return filepath.Join(dir, "nope.bin") }, "amd64", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := VerifyELF(c.path(), c.goarch)
			if c.wantErr {
				if err == nil {
					t.Fatal("应拒绝，实际通过")
				}
				if !errors.Is(err, ErrBadELF) {
					t.Fatalf("错误应包裹 ErrBadELF，实得 %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("应通过，实得 %v", err)
			}
		})
	}
}

// ---------- ReplaceBinary / RollbackBinary ----------

func TestReplaceBinaryFirstInstall(t *testing.T) {
	dir := t.TempDir()
	newPath := writeTempFile(t, dir, "new.bin", []byte("NEW"), 0o644)
	target := filepath.Join(dir, "target.bin")

	backup, err := ReplaceBinary(newPath, target)
	if err != nil {
		t.Fatalf("首次落地失败: %v", err)
	}
	if backup != "" {
		t.Fatalf("目标不存在时不应有备份，实得 %q", backup)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "NEW" {
		t.Fatalf("目标内容=%q want NEW", got)
	}
	fi, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	// Windows 的 os.Chmod 只切换只读位，无法表达 Unix 可执行位；该断言仅在
	// 真正会走 Linux 自更新的平台上有意义。
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o111 == 0 {
		t.Fatalf("目标必须可执行，mode=%v", fi.Mode())
	}
}

func TestReplaceBinaryBacksUpAndPreservesExec(t *testing.T) {
	dir := t.TempDir()
	target := writeTempFile(t, dir, "target.bin", []byte("OLD"), 0o640)
	// 0640 没有执行位：替换后仍须可执行（服务需要）。
	newPath := writeTempFile(t, dir, "new.bin", []byte("NEW"), 0o600)

	backup, err := ReplaceBinary(newPath, target)
	if err != nil {
		t.Fatalf("替换失败: %v", err)
	}
	if backup == "" {
		t.Fatal("替换已有文件时必须返回备份路径")
	}
	if filepath.Base(backup) != "target.bin.bak" {
		t.Fatalf("备份名=%q want target.bin.bak", filepath.Base(backup))
	}
	old, err := os.ReadFile(backup)
	if err != nil || string(old) != "OLD" {
		t.Fatalf("备份内容=%q err=%v want OLD", old, err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "NEW" {
		t.Fatalf("目标内容=%q err=%v want NEW", got, err)
	}
	fi, _ := os.Stat(target)
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o111 == 0 {
		t.Fatalf("替换后必须可执行，mode=%v", fi.Mode())
	}
	// 暂存文件不得残留。
	if _, statErr := os.Stat(target + ".new.tmp"); !os.IsNotExist(statErr) {
		t.Fatalf("暂存文件应已清理，stat=%v", statErr)
	}
}

func TestReplaceBinarySymlinkResolved(t *testing.T) {
	dir := t.TempDir()
	real := writeTempFile(t, dir, "real.bin", []byte("OLD"), 0o700)
	link := filepath.Join(dir, "link.bin")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("当前平台不支持创建符号链接: %v", err)
	}
	newPath := writeTempFile(t, dir, "new.bin", []byte("NEW"), 0o600)

	backup, err := ReplaceBinary(newPath, link)
	if err != nil {
		t.Fatalf("替换符号链接失败: %v", err)
	}
	// 链接本身必须保持为链接，替换的是真实文件。
	if li, lerr := os.Lstat(link); lerr != nil || li.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("符号链接被破坏: %v", lerr)
	}
	if r, _ := filepath.EvalSymlinks(link); r != real {
		t.Fatalf("链接目标变了: %q want %q", r, real)
	}
	got, _ := os.ReadFile(real)
	if string(got) != "NEW" {
		t.Fatalf("真实文件内容=%q want NEW", got)
	}
	if filepath.Base(backup) != "real.bin.bak" {
		t.Fatalf("备份应落在真实文件旁，实得 %q", backup)
	}
	if err := RollbackBinary(backup, link); err != nil {
		t.Fatalf("回滚失败: %v", err)
	}
	got, _ = os.ReadFile(real)
	if string(got) != "OLD" {
		t.Fatalf("回滚后真实文件=%q want OLD", got)
	}
}

func TestReplaceBinaryRejectsBadInput(t *testing.T) {
	dir := t.TempDir()
	good := writeTempFile(t, dir, "good.bin", []byte("X"), 0o644)
	sub := filepath.Join(dir, "subdir")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name          string
		newPath, targ string
	}{
		{"empty target", good, ""},
		{"empty new", "", filepath.Join(dir, "t.bin")},
		{"missing new", filepath.Join(dir, "absent.bin"), filepath.Join(dir, "t2.bin")},
		{"new is dir", sub, filepath.Join(dir, "t3.bin")},
		{"target is dir", good, sub},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := ReplaceBinary(c.newPath, c.targ); err == nil {
				t.Fatal("应报错，实际成功")
			}
		})
	}
}

func TestRollbackBinary(t *testing.T) {
	dir := t.TempDir()
	target := writeTempFile(t, dir, "target.bin", []byte("NEW"), 0o755)
	backup := writeTempFile(t, dir, "target.bin.bak", []byte("OLD"), 0o755)

	if err := RollbackBinary(backup, target); err != nil {
		t.Fatalf("回滚失败: %v", err)
	}
	got, _ := os.ReadFile(target)
	if string(got) != "OLD" {
		t.Fatalf("回滚后内容=%q want OLD", got)
	}
	if err := RollbackBinary("", target); err == nil {
		t.Fatal("空备份路径应报错")
	}
	if err := RollbackBinary(filepath.Join(dir, "nope.bak"), target); err == nil {
		t.Fatal("缺失备份应报错")
	}
	if err := RollbackBinary(backup, ""); err == nil {
		t.Fatal("空目标路径应报错")
	}
}

// ---------- verifyFile 回读校验 ----------

func TestVerifyFileReadback(t *testing.T) {
	dir := t.TempDir()
	body := []byte("payload-for-verify")
	p := writeTempFile(t, dir, "p.bin", body, 0o644)
	sum := sha256.Sum256(body)
	good := hex.EncodeToString(sum[:])

	if err := verifyFile(p, good); err != nil {
		t.Fatalf("正确哈希应通过: %v", err)
	}
	if err := verifyFile(p, strings.ToUpper(good)); err != nil {
		t.Fatalf("大写哈希也应通过（归一化）: %v", err)
	}
	bad := strings.Repeat("0", 64)
	if err := verifyFile(p, bad); !errors.Is(err, ErrChecksum) {
		t.Fatalf("错误哈希应返回 ErrChecksum，实得 %v", err)
	}
	if err := verifyFile(filepath.Join(dir, "missing.bin"), good); err == nil {
		t.Fatal("缺失文件应报错")
	}
}

// ---------- ApplyBinary ----------

// newLinuxApplier 用可控依赖构造 Applier；verify 为 nil 时保留平台默认行为。
func newLinuxApplier(t *testing.T, dir string, verify func(string) error, mirrors []string) *Applier {
	t.Helper()
	return New(Options{
		DataDir:          filepath.Join(dir, "data"),
		InstallDir:       dir,
		Now:              time.Now,
		AllowHTTP:        true,
		HTTP:             &http.Client{Timeout: 20 * time.Second},
		DiskFree:         func(string) (int64, error) { return 1 << 40, nil },
		MinFree:          1,
		DownloadAttempts: 1,
		VerifyBinary:     verify,
		Mirrors:          mirrors,
	})
}

func TestApplyBinarySuccessAndReconcile(t *testing.T) {
	body := append(elfForArch(runtime.GOARCH), []byte("payload")...)
	sum := sha256.Sum256(body)
	sha := hex.EncodeToString(sum[:])

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", itoa(len(body)))
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	dir := t.TempDir()
	target := writeTempFile(t, dir, "wb2api", []byte("OLD-BINARY"), 0o755)

	var verified atomic.Int32
	a := newLinuxApplier(t, dir, func(p string) error {
		verified.Add(1)
		return VerifyELF(p, runtime.GOARCH)
	}, nil)

	st, backup, err := a.ApplyBinary(context.Background(), "1.0.0", "1.0.1", MSI{
		Name: "wb2api-linux-amd64", URL: srv.URL + "/wb2api-linux-amd64", SHA256: sha, Size: int64(len(body)),
	}, target)
	if err != nil {
		t.Fatalf("ApplyBinary: %v", err)
	}
	if st.Stage != StageInstall || st.To != "1.0.1" || st.MSIPath != target {
		t.Fatalf("状态不符: %+v", st)
	}
	if verified.Load() != 1 {
		t.Fatalf("VerifyBinary 应调用 1 次，实得 %d", verified.Load())
	}
	if backup == "" {
		t.Fatal("已有目标文件时必须返回备份路径")
	}
	if got, _ := os.ReadFile(backup); string(got) != "OLD-BINARY" {
		t.Fatalf("备份内容=%q", got)
	}
	if got, _ := os.ReadFile(target); !bytes.Equal(got, body) {
		t.Fatalf("目标未被新二进制替换（len=%d want %d）", len(got), len(body))
	}
	// 成功路径保留 update.lock，交由新进程 Reconcile 收尾。
	if _, err := os.Stat(a.lockPath()); err != nil {
		t.Fatalf("成功路径应保留 update.lock: %v", err)
	}
	// 下载临时文件不得残留。
	if _, err := os.Stat(filepath.Join(dir, ".update", "wb2api-linux-amd64")); !os.IsNotExist(err) {
		t.Fatalf(".update 下不应残留下载文件: %v", err)
	}

	rec := a.Reconcile("1.0.1")
	if rec.Stage != StageDone {
		t.Fatalf("Reconcile 后应为 done，实得 %+v", rec)
	}
	if _, err := os.Stat(a.lockPath()); !os.IsNotExist(err) {
		t.Fatalf("Reconcile 应清理锁: %v", err)
	}
	if disk := a.readStateFile(); disk.Stage != StageDone {
		t.Fatalf("状态文件应为 done，实得 %+v", disk)
	}
}

func TestApplyBinaryMarkFailedClearsLock(t *testing.T) {
	body := []byte("whatever")
	sum := sha256.Sum256(body)
	sha := hex.EncodeToString(sum[:])
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	dir := t.TempDir()
	target := writeTempFile(t, dir, "wb2api", []byte("OLD"), 0o755)
	a := newLinuxApplier(t, dir, func(string) error { return nil }, nil)

	if _, _, err := a.ApplyBinary(context.Background(), "1.0.0", "1.0.1", MSI{
		Name: "bin", URL: srv.URL + "/bin", SHA256: sha, Size: int64(len(body)),
	}, target); err != nil {
		t.Fatalf("ApplyBinary: %v", err)
	}
	a.MarkFailed("重启新版本失败（已回滚）")
	if st := a.State(); st.Stage != StageFailed || !strings.Contains(st.Error, "重启") {
		t.Fatalf("MarkFailed 状态不符: %+v", st)
	}
	if _, err := os.Stat(a.lockPath()); !os.IsNotExist(err) {
		t.Fatalf("MarkFailed 应清理锁: %v", err)
	}
	if disk := a.readStateFile(); disk.Stage != StageFailed {
		t.Fatalf("MarkFailed 应持久化 failed，实得 %+v", disk)
	}
}

func TestApplyBinaryChecksumMismatchLeavesTargetIntact(t *testing.T) {
	body := []byte("real-payload")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	dir := t.TempDir()
	target := writeTempFile(t, dir, "wb2api", []byte("OLD"), 0o755)
	a := newLinuxApplier(t, dir, func(string) error { return nil }, nil)

	st, backup, err := a.ApplyBinary(context.Background(), "1.0.0", "1.0.1", MSI{
		Name: "bin", URL: srv.URL + "/bin", SHA256: strings.Repeat("a", 64), Size: int64(len(body)),
	}, target)
	if !errors.Is(err, ErrChecksum) {
		t.Fatalf("应返回 ErrChecksum，实得 %v", err)
	}
	if backup != "" {
		t.Fatalf("失败时不应返回备份，实得 %q", backup)
	}
	if st.Stage != StageFailed {
		t.Fatalf("失败状态不符: %+v", st)
	}
	if got, _ := os.ReadFile(target); string(got) != "OLD" {
		t.Fatalf("失败时目标被改动: %q", got)
	}
	if _, err := os.Stat(a.lockPath()); !os.IsNotExist(err) {
		t.Fatalf("失败时必须释放锁: %v", err)
	}
}

func TestApplyBinaryBadELFLeavesTargetIntact(t *testing.T) {
	body := []byte("<html>not an elf</html>")
	sum := sha256.Sum256(body)
	sha := hex.EncodeToString(sum[:])
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	dir := t.TempDir()
	target := writeTempFile(t, dir, "wb2api", []byte("OLD"), 0o755)
	a := newLinuxApplier(t, dir, func(p string) error { return VerifyELF(p, "amd64") }, nil)

	st, backup, err := a.ApplyBinary(context.Background(), "1.0.0", "1.0.1", MSI{
		Name: "bin", URL: srv.URL + "/bin", SHA256: sha, Size: int64(len(body)),
	}, target)
	if !errors.Is(err, ErrBadELF) {
		t.Fatalf("应返回 ErrBadELF，实得 %v", err)
	}
	if backup != "" || st.Stage != StageFailed {
		t.Fatalf("失败路径状态不符: backup=%q st=%+v", backup, st)
	}
	if got, _ := os.ReadFile(target); string(got) != "OLD" {
		t.Fatalf("ELF 校验失败时目标被改动: %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, ".update", "bin")); !os.IsNotExist(err) {
		t.Fatalf("ELF 校验失败应删除下载文件: %v", err)
	}
	if _, err := os.Stat(a.lockPath()); !os.IsNotExist(err) {
		t.Fatalf("失败时必须释放锁: %v", err)
	}
}

func TestApplyBinaryMissingTargetExe(t *testing.T) {
	dir := t.TempDir()
	a := newLinuxApplier(t, dir, func(string) error { return nil }, nil)
	st, _, err := a.ApplyBinary(context.Background(), "1.0.0", "1.0.1",
		MSI{Name: "bin", URL: "https://example.com/bin", SHA256: strings.Repeat("a", 64)}, "  ")
	if err == nil {
		t.Fatal("空 targetExe 应报错")
	}
	if st.Stage != StageFailed {
		t.Fatalf("状态应为 failed: %+v", st)
	}
	if _, statErr := os.Stat(a.lockPath()); !os.IsNotExist(statErr) {
		t.Fatalf("不应创建锁: %v", statErr)
	}
}

func TestApplyBinaryRejectsConcurrentLock(t *testing.T) {
	body := []byte("payload")
	sum := sha256.Sum256(body)
	sha := hex.EncodeToString(sum[:])
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	dir := t.TempDir()
	target := writeTempFile(t, dir, "wb2api", []byte("OLD"), 0o755)
	a := newLinuxApplier(t, dir, func(string) error { return nil }, nil)
	if err := os.MkdirAll(filepath.Dir(a.lockPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	// 新锁未过期 → 必须拒绝。
	if err := os.WriteFile(a.lockPath(), []byte("pid=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := a.ApplyBinary(context.Background(), "1.0.0", "1.0.1", MSI{
		Name: "bin", URL: srv.URL + "/bin", SHA256: sha, Size: int64(len(body)),
	}, target)
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("应返回 ErrBusy，实得 %v", err)
	}
	if got, _ := os.ReadFile(target); string(got) != "OLD" {
		t.Fatalf("锁占用时目标被改动: %q", got)
	}
}

func TestApplyBinaryRejectsInsufficientSpace(t *testing.T) {
	dir := t.TempDir()
	target := writeTempFile(t, dir, "wb2api", []byte("OLD"), 0o755)
	a := New(Options{
		DataDir:    filepath.Join(dir, "data"),
		InstallDir: dir,
		Now:        time.Now,
		AllowHTTP:  true,
		DiskFree:   func(string) (int64, error) { return 0, nil },
		MinFree:    1,
	})
	_, _, err := a.ApplyBinary(context.Background(), "1.0.0", "1.0.1",
		MSI{Name: "bin", URL: "https://example.com/bin", SHA256: strings.Repeat("a", 64), Size: 1}, target)
	if !errors.Is(err, ErrNoSpace) {
		t.Fatalf("应返回 ErrNoSpace，实得 %v", err)
	}
	if got, _ := os.ReadFile(target); string(got) != "OLD" {
		t.Fatalf("空间不足时目标被改动: %q", got)
	}
}

func TestApplyBinaryRejectsPlainHTTP(t *testing.T) {
	dir := t.TempDir()
	target := writeTempFile(t, dir, "wb2api", []byte("OLD"), 0o755)
	a := New(Options{
		DataDir:    filepath.Join(dir, "data"),
		InstallDir: dir,
		Now:        time.Now, // AllowHTTP 故意关闭
		DiskFree:   func(string) (int64, error) { return 1 << 40, nil },
		MinFree:    1,
	})
	_, _, err := a.ApplyBinary(context.Background(), "1.0.0", "1.0.1",
		MSI{Name: "bin", URL: "http://example.com/bin", SHA256: strings.Repeat("a", 64)}, target)
	if !errors.Is(err, ErrScheme) {
		t.Fatalf("应返回 ErrScheme，实得 %v", err)
	}
	if _, statErr := os.Stat(a.lockPath()); !os.IsNotExist(statErr) {
		t.Fatalf("校验失败不应创建锁: %v", statErr)
	}
}

func TestApplyBinaryFallsBackToMirror(t *testing.T) {
	body := append(elfForArch(runtime.GOARCH), []byte("mirror")...)
	sum := sha256.Sum256(body)
	sha := hex.EncodeToString(sum[:])

	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer primary.Close()
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	defer mirror.Close()

	dir := t.TempDir()
	target := writeTempFile(t, dir, "wb2api", []byte("OLD"), 0o755)
	a := newLinuxApplier(t, dir, func(p string) error { return VerifyELF(p, runtime.GOARCH) }, []string{mirror.URL})

	st, _, err := a.ApplyBinary(context.Background(), "1.0.0", "1.0.1", MSI{
		Name: "bin", URL: primary.URL + "/bin", SHA256: sha, Size: int64(len(body)),
	}, target)
	if err != nil {
		t.Fatalf("应回退镜像成功: %v", err)
	}
	if st.Stage != StageInstall {
		t.Fatalf("状态=%+v want install", st)
	}
	if got, _ := os.ReadFile(target); !bytes.Equal(got, body) {
		t.Fatal("镜像下载内容未落到目标")
	}
}

// 默认校验（VerifyBinary=nil）在 Linux 上必须拒绝非 ELF；其它平台保持旧行为。
func TestApplyBinaryDefaultVerifyFollowsPlatform(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("默认 ELF 校验只在 Linux 生效")
	}
	body := []byte("<html>not elf</html>")
	sum := sha256.Sum256(body)
	sha := hex.EncodeToString(sum[:])
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	dir := t.TempDir()
	target := writeTempFile(t, dir, "wb2api", []byte("OLD"), 0o755)
	a := newLinuxApplier(t, dir, nil, nil)
	_, _, err := a.ApplyBinary(context.Background(), "1.0.0", "1.0.1", MSI{
		Name: "bin", URL: srv.URL + "/bin", SHA256: sha, Size: int64(len(body)),
	}, target)
	if !errors.Is(err, ErrBadELF) {
		t.Fatalf("Linux 默认应拒绝非 ELF，实得 %v", err)
	}
	if got, _ := os.ReadFile(target); string(got) != "OLD" {
		t.Fatalf("默认校验失败时目标被改动: %q", got)
	}
}

// ---------- ExecSelf ----------

// Windows 无法原地替换运行中的镜像：ExecSelf 必须明确返回 ErrNotRunnable。
func TestExecSelfWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("仅验证 Windows 分支（非 Windows 调用会替换测试进程自身）")
	}
	if err := ExecSelf("C:\\does-not-matter.exe", nil); !errors.Is(err, ErrNotRunnable) {
		t.Fatalf("Windows ExecSelf 应返回 ErrNotRunnable，实得 %v", err)
	}
}

// itoa 避免为了一个整数引入 strconv（与测试主体无关）。
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

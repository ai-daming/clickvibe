//go:build windows

package server

// Windows 第五阶段验收：Server 在中文目录下正常工作——SQLite 日志索引
// 关闭重开仍读到实表数据；原子写在与一个不共享 DELETE 权限的句柄并存时
// 必须失败且旧内容不变，句柄关闭后即可替换成功。

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWindowsServerIndexAndAtomicWrite(t *testing.T) {
	s := &Server{root: t.TempDir(), now: time.Now}
	if err := os.MkdirAll(filepath.Join(s.root, "tmp"), 0700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(s.root, "存储", "演示项目")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	// The SQLite index is a real table across a close/reopen cycle, in a
	// Chinese-named directory.
	dbPath := filepath.Join(dir, "索引.sqlite3")
	db, err := openLogIndex(dbPath, true)
	if err != nil {
		t.Fatal("open create:", err)
	}
	const want = "中文值"
	if _, err := db.Exec(`INSERT OR REPLACE INTO meta(k,v) VALUES ('探针',?)`, want); err != nil {
		db.Close()
		t.Fatal("insert:", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal("close:", err)
	}
	db2, err := openLogIndex(dbPath, false)
	if err != nil {
		t.Fatal("reopen:", err)
	}
	var got string
	if err := db2.QueryRow(`SELECT v FROM meta WHERE k='探针'`).Scan(&got); err != nil {
		db2.Close()
		t.Fatal("select:", err)
	}
	if err := db2.Close(); err != nil {
		t.Fatal("close 2:", err)
	}
	if got != want {
		t.Fatalf("reopened index read %q, want %q", got, want)
	}

	// An atomic write replaces the file by rename; a handle opened
	// without FILE_SHARE_DELETE keeps the old name pinned, so the
	// replacement must fail and the old content must stay untouched.
	target := filepath.Join(dir, "事实.json")
	if err := s.atomicWrite(target, map[string]string{"v": "旧"}); err != nil {
		t.Fatal("first atomic write:", err)
	}
	p, err := windows.UTF16PtrFromString(target)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, // no FILE_SHARE_DELETE
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal("open held handle:", err)
	}
	if err := s.atomicWrite(target, map[string]string{"v": "新"}); err == nil {
		windows.CloseHandle(h)
		t.Fatal("replacement succeeded while a handle denied FILE_SHARE_DELETE")
	}
	held, err := os.ReadFile(target)
	if err != nil {
		windows.CloseHandle(h)
		t.Fatal("read held:", err)
	}
	if string(held) != `{"v":"旧"}`+"\n" {
		windows.CloseHandle(h)
		t.Fatalf("old content changed under the held handle: %q", held)
	}
	if err := windows.CloseHandle(h); err != nil {
		t.Fatal("close held handle:", err)
	}
	// Once the handle is closed, the replacement goes through.
	if err := s.atomicWrite(target, map[string]string{"v": "新"}); err != nil {
		t.Fatal("atomic write after close:", err)
	}
	freed, err := os.ReadFile(target)
	if err != nil {
		t.Fatal("read after close:", err)
	}
	if string(freed) != `{"v":"新"}`+"\n" {
		t.Fatalf("replacement content wrong: %q", freed)
	}
}

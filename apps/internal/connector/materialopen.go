package connector

import (
	"os"
)

// openMaterialFile opens one registered material id under the scoped
// materials root with the shared identity and link verification used by
// download reading and private archiving. It opens only after root.Lstat,
// then cross-checks os.SameFile between the initial info, the opened
// handle and a fresh Lstat of the same id, and requires the opened handle
// to be regular, so a swap or an out-of-store link can never be read. It
// returns missing=true for an absent, non-regular, hard-linked, reparse or
// swapped file (an honest gap that archiving records as missing and
// downloads refuse), and err only for a transient I/O error the caller may
// retry.
func openMaterialFile(root *os.Root, id string) (*os.File, bool, error) {
	info, err := root.Lstat(id)
	if os.IsNotExist(err) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() || materialBlocked(info) {
		return nil, true, nil
	}
	f, err := root.OpenFile(id, materialReadFlags(), 0)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, true, nil
		}
		return nil, false, err
	}
	opened, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, false, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		f.Close()
		return nil, true, nil
	}
	// 句柄信息读取失败按临时错误返回，不误判为缺失。
	blocked, err := openedMaterialBlocked(f, opened)
	if err != nil {
		f.Close()
		return nil, false, err
	}
	if blocked {
		f.Close()
		return nil, true, nil
	}
	if again, lerr := root.Lstat(id); lerr != nil || !os.SameFile(again, opened) {
		f.Close()
		return nil, true, nil
	}
	return f, false, nil
}

package storage

// WriteBack 记住内存数据是否还有改动没写进磁盘，写入失败的改动留到下一次 Flush，并发由调用方控制
type WriteBack struct {
	path    string
	pending bool
}

func NewWriteBack(path string) *WriteBack {
	return &WriteBack{path: path}
}

func (w *WriteBack) MarkChanged() {
	w.pending = true
}

// Flush 在有未写入的改动时把完整数据 value 写进磁盘，没有时不碰文件
func (w *WriteBack) Flush(value any) error {
	if !w.pending {
		return nil
	}
	if err := SaveJSONFile(w.path, value); err != nil {
		return err
	}
	w.pending = false
	return nil
}

package storage

func syncDir(string) error {
	// Windows 不支持目录 fsync，跳过此步骤；文件内容仍由临时文件 Sync 刷新
	return nil
}

package main

import (
	"fmt"
	"io"

	"github.com/bukahou/haro/internal/sqliteschema"
)

// restoreDatabase 执行 -restore-db：from 为空时列出 database 有哪些备份；给了就还原成那一份。
// 要先停下服务端：它开着库时换文件，正在写的那份会盖回来。
func restoreDatabase(out io.Writer, database, from string) error {
	if from == "" {
		backups, err := sqliteschema.Backups(database)
		if err != nil {
			return err
		}
		if len(backups) == 0 {
			return fmt.Errorf("%s 没有备份", database)
		}
		fmt.Fprintf(out, "%s 的备份（新的在前），用 -from 指定一份：\n", database)
		for _, backup := range backups {
			fmt.Fprintf(out, "  %s  %s\n", backup.SavedAt.Local().Format("2006-01-02 15:04:05"), backup.Path)
		}
		return nil
	}
	replaced, err := sqliteschema.Restore(database, from)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "还原好了：%s 现在是 %s 的内容。原来的留在 %s，确认没问题再删。\n", database, from, replaced)
	return nil
}

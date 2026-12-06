// Command configreload reads its YAML config through fileutils.Cache while
// the writer publishes each version with WriteFileAtomic.
// configreload 演示写者整体发布 YAML 配置，读者通过 fileutils.Cache 重载。
package main

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/apus-run/gala/pkg/fileutils"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	dir, err := os.MkdirTemp("", "configreload")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	// In production the config ships with the binary in /etc/gala or the
	// working directory; Search finds it without hard-coding the install path.
	// 生产环境中配置随二进制放在 /etc/gala 或工作目录；
	// Search 无需硬编码安装路径即可找到它。
	cfgPath := filepath.Join(dir, "gateway.yaml")
	const upstream = "upstream: http://10.0.0.5:8080\n"
	if err := fileutils.WriteFileAtomic(cfgPath, "rate_limit: 100\n"+upstream); err != nil {
		return err
	}
	path, err := fileutils.Search("gateway.yaml", dir)
	if err != nil {
		return err
	}

	var cfg fileutils.Cache

	// Serve some requests with the current config.
	// 用当前配置服务若干请求。
	for i := range 3 {
		b, err := cfg.ReadFile(path)
		if err != nil {
			return err
		}
		fmt.Printf("request %d uses: %s", i+1, firstLine(b))
	}

	// Ops raises the rate limit. The size changes, so the next read sees it.
	// 运维调高限流值。文件大小变化，下一次读取即可看到。
	if err := fileutils.WriteFileAtomic(path, "rate_limit: 1000\n"+upstream); err != nil {
		return err
	}
	b, err := cfg.ReadFile(path)
	if err != nil {
		return err
	}
	fmt.Printf("after reload: %s", firstLine(b))
	return nil
}

// firstLine returns the first line of b, keeping its newline.
// firstLine 返回 b 的第一行，保留行尾换行符。
func firstLine(b []byte) string {
	line, _, _ := bytes.Cut(b, []byte("\n"))
	return string(line) + "\n"
}

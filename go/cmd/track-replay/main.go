// 命令 track-replay 从黄金 JSONL 逐帧验证 Go BoT-SORT，并用 JSON 报告第一处差异。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/Squid2333/invisiscan-ai/go/internal/track"
)

// main 输出机器可读报告。退出码 1 表示跟踪结果有差异，2 表示无法读取或执行回放。
func main() {
	directory := flag.String("golden", "", "包含 manifest.json 和 JSONL 的黄金数据目录")
	flag.Parse()
	if *directory == "" || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	report, err := track.ReplayGolden(*directory)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	output := json.NewEncoder(os.Stdout)
	output.SetIndent("", "  ")
	if err := output.Encode(report); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if !report.Passed {
		os.Exit(1)
	}
}

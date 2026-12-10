package stepplan

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// contextDiagFile 记录检查点回注事件，便于确认压缩后任务是否被恢复。
const contextDiagFile = "step-plan-context-diag.log"

// logCheckpointRestore 仅在确实回注了任务检查点时追加一行，正常请求零落盘。
func logCheckpointRestore(checkpointID string, injectedBytes int) {
	if checkpointID == "" {
		return
	}
	line := fmt.Sprintf("%s checkpoint_restored thread=%s injected_bytes=%d\n",
		time.Now().Format(time.RFC3339Nano), checkpointID, injectedBytes)
	path := filepath.Join(os.TempDir(), contextDiagFile)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(line)
}

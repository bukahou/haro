package pdfpages

import (
	"os"
	"syscall"
)

// limitSelf 限住这个进程自己：内存（真的用到的，不算预留的地址）、处理器时间；整台机器内存不够时先挑它。容器内存不够时多半是
// 整个容器一起结束（Kubernetes 1.28 起默认这样），所以靠的是前两样把它限住。限不住的照样数，还有 Count 的时限。
func limitSelf() {
	seconds := uint64(countTimeout.Seconds())
	_ = syscall.Setrlimit(syscall.RLIMIT_DATA, &syscall.Rlimit{Cur: counterMemory, Max: counterMemory})
	_ = syscall.Setrlimit(syscall.RLIMIT_CPU, &syscall.Rlimit{Cur: seconds, Max: seconds})
	_ = syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{})
	_ = os.WriteFile("/proc/self/oom_score_adj", []byte("1000"), 0o600)
}

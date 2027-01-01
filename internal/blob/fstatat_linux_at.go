//go:build linux && (arm64 || riscv64)

package blob

import "syscall"

const sysFstatat = syscall.SYS_FSTATAT

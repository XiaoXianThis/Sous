package guestwork

import "errors"

const (
	FailureVMStart      = "vm_start"
	FailureImage        = "image"
	FailureCopy         = "copy"
	FailureNetwork      = "network"
	FailureAgentInstall = "agent_install"
	FailureRuntime      = "runner_failed"
)

type ExecutionFailure string

func (f ExecutionFailure) Error() string { return string(f) }

func FailureCode(err error) string {
	var f ExecutionFailure
	if errors.As(err, &f) && IsFailureCode(string(f)) {
		return string(f)
	}
	return FailureRuntime
}

func IsFailureCode(code string) bool {
	switch code {
	case FailureVMStart, FailureImage, FailureCopy, FailureNetwork, FailureAgentInstall, FailureRuntime:
		return true
	}
	return false
}

func FailureText(code string) string {
	switch code {
	case FailureVMStart:
		return "工作机未能启动或连接，请检查本机运行环境。"
	case FailureImage:
		return "工作机镜像无法读取或导入，请检查随包镜像。"
	case FailureCopy:
		return "无法准备项目副本，请核对项目位置和授权。"
	case FailureNetwork:
		return "助手的模型连接不可用，请检查模型连接。"
	case FailureAgentInstall:
		return "助手或客体驱动未能安装或初始化，请检查运行环境。"
	default:
		return "隔离执行未能完成，请检查本机诊断。"
	}
}

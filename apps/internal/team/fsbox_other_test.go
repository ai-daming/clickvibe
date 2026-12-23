//go:build !linux && !darwin

package team

// fsboxToolPath 在这些平台上仅为让原有 Unix 夹具能编译而声明；
// 生产 sandboxArgv 仍不支持且不会读取这个变量。
var fsboxToolPath string

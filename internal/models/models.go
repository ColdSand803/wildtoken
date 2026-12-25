// Package models 定义数据库层、代理层和处理函数层共用的请求、响应和数据行结构。
package models

// ErrString 是校验失败的错误，只带一条给调用方看的消息，对应 Rust 版校验函数的
// `Result<(), &'static str>` 约定。
type ErrString string

func (e ErrString) Error() string { return string(e) }

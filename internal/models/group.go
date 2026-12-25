package models

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	GroupNameMaxChars        = 60
	GroupDescriptionMaxChars = 200
)

// DefaultGroupID 是预置的分组，渠道和令牌没有指定分组时都归到这里。它不能改名，
// 也不能删除：分组没了，令牌会一个渠道都访问不到，而且没有任何提示。
const DefaultGroupID int64 = 1

// Group 限定下游令牌能访问哪些渠道。
type Group struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
	// UpstreamCount 和 TokenCount 是分组里的渠道数和令牌数，控制台删除前据此
	// 提醒：令牌会移到默认分组。
	UpstreamCount int64 `json:"upstream_count"`
	TokenCount    int64 `json:"token_count"`
	// IsDefault 标记控制台不能提供删除入口的那个分组。
	IsDefault bool `json:"is_default"`
}

// GroupIn 是创建和更新共用的载荷。
type GroupIn struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// Validate 校验的是最终会存下的值，并把它们规整好；描述因此和名称一样，先去掉
// 首尾空白再量长度。
func (g *GroupIn) Validate() error {
	name := strings.TrimSpace(g.Name)
	if name == "" || utf8.RuneCountInString(name) > GroupNameMaxChars {
		return ErrString("group name must be between 1 and 60 characters")
	}
	if strings.ContainsFunc(name, unicode.IsControl) {
		return ErrString("group name must not contain control characters")
	}

	description := strings.TrimSpace(g.Description)
	if utf8.RuneCountInString(description) > GroupDescriptionMaxChars {
		return ErrString("group description must be at most 200 characters")
	}
	if strings.ContainsFunc(description, unicode.IsControl) {
		return ErrString("group description must not contain control characters")
	}

	g.Name = name
	g.Description = description
	return nil
}

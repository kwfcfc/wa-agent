// SPDX-License-Identifier: LicenseRef-MITNC-1.0

package waagent

import "reflect"

// Texts are the strings the bridge itself sends or shows the model.
// Fields left empty fall back to DefaultTexts. Placeholders are fmt verbs.
type Texts struct {
	Help string

	NewSession         string // %s = session label
	Switched           string // %s = session label
	Renamed            string // %s = session label
	Cleared            string // %s = session label
	Deleted            string // %s = session label
	NoSessions         string
	NotFound           string // %s = what the user typed
	ListHeader         string
	ListLine           string // %s marker, %d seq, %s name, %s last active
	UsageSwitch        string
	UsageRename        string
	DefaultSessionName string // %d = seq
	// SessionLabel (%d = seq, %s = name) prefixes replies when a chat has
	// several sessions.
	SessionLabel string

	LLMError      string
	Stopped       string // a running reply was cancelled by /stop
	NothingToStop string
	// IdleReset (%s = idle duration) prefixes the first reply of a fresh
	// context.
	IdleReset string

	// MediaNote (%s = kind name, %s = MIME type): media the model cannot
	// take.
	MediaNote       string
	MediaTooLarge   string // %s = kind name
	MediaFailed     string // %s = kind name
	UnsupportedType string // %s = WhatsApp message type
	ReactionNote    string // %s = emoji, %s = snippet of the reacted message
	CaptionNote     string // %s = caption, appended to a media note
	FileTooLarge    string // %s = file name

	KindImage, KindAudio, KindVoice, KindVideo, KindDocument, KindSticker string
}

// DefaultTexts returns the built-in (Chinese) strings.
func DefaultTexts() Texts {
	return Texts{
		Help: "可用命令：\n" +
			"/new [名称] 开启新会话\n" +
			"/list 查看全部会话\n" +
			"/switch <编号> 切换会话\n" +
			"/rename <名称> 重命名当前会话\n" +
			"/clear 清空当前会话上下文，重新开始\n" +
			"/stop 停止正在生成的回复\n" +
			"/delete [编号] 删除会话\n" +
			"提示：长按回复我某条旧消息，会自动发到那条消息所属的会话。",
		NewSession:         "已开启新会话 %s",
		Switched:           "已切换到 %s",
		Renamed:            "已重命名为 %s",
		Cleared:            "已清空 %s 的上下文",
		Deleted:            "已删除 %s",
		NoSessions:         "还没有会话，直接发消息就会自动创建。",
		NotFound:           "没有找到会话：%s",
		ListHeader:         "会话列表（▶ 为当前会话）：",
		ListLine:           "%s #%d %s · %s",
		UsageSwitch:        "用法：/switch <编号>",
		UsageRename:        "用法：/rename <名称>",
		DefaultSessionName: "会话 %d",
		SessionLabel:       "〔#%d %s〕",
		LLMError:           "抱歉，处理这条消息时出错了，请稍后再试。",
		Stopped:            "已停止当前回复。",
		NothingToStop:      "当前没有正在生成的回复。",
		IdleReset:          "（已经 %s 没有对话，已开始新的上下文）",
		MediaNote:          "[用户发送了%s（%s），当前模型无法直接查看]",
		MediaTooLarge:      "[用户发送了%s，文件太大，未下载]",
		MediaFailed:        "[用户发送了%s，但下载失败]",
		UnsupportedType:    "[用户发送了一条 %s 类型的消息，暂不支持读取]",
		ReactionNote:       "[用户对你的消息“%[2]s”回应了 %[1]s]",
		CaptionNote:        " 附言：%s",
		FileTooLarge:       "（附件 %s 太大，无法通过 WhatsApp 发送）",
		KindImage:          "一张图片",
		KindAudio:          "一段音频",
		KindVoice:          "一条语音",
		KindVideo:          "一段视频",
		KindDocument:       "一个文件",
		KindSticker:        "一个贴纸",
	}
}

func (t Texts) withDefaults() Texts {
	d := DefaultTexts()
	tv := reflect.ValueOf(&t).Elem()
	dv := reflect.ValueOf(d)
	for i := 0; i < tv.NumField(); i++ {
		if f := tv.Field(i); f.Kind() == reflect.String && f.String() == "" {
			f.SetString(dv.Field(i).String())
		}
	}
	return t
}

func (t Texts) kindName(k PartKind, voice bool) string {
	switch k {
	case PartImage:
		return t.KindImage
	case PartAudio:
		if voice {
			return t.KindVoice
		}
		return t.KindAudio
	case PartVideo:
		return t.KindVideo
	case PartDocument:
		return t.KindDocument
	case PartSticker:
		return t.KindSticker
	}
	return string(k)
}

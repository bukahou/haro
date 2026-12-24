package conversationstore

import (
	"encoding/json"
	"fmt"

	"github.com/bukahou/haro/internal/brain"
)

// 主人一句带了几张图时，全部的编号在消息里（brain.ChatMessage.Attachments），另外在完整记录的 pictures 列里再存一份：
// 旧版程序只认得第一张，它重写消息时会丢掉其余的，但不碰这一列。读的时候照这一列补回来。

// picturesColumn 是一轮里主人带的图片，存进 transcript.pictures；没有时为空。
func picturesColumn(messages []brain.ChatMessage) (string, error) {
	for _, message := range messages {
		if len(message.Attachments) > 0 {
			data, err := json.Marshal(message.Attachments)
			return string(data), err
		}
	}
	return "", nil
}

// filesColumn 是一轮里主人发的文件，存进 transcript.files；没有时为空。
func filesColumn(messages []brain.ChatMessage) (string, error) {
	for _, message := range messages {
		if len(message.Files) > 0 {
			data, err := json.Marshal(message.Files)
			return string(data), err
		}
	}
	return "", nil
}

// restoreAttached 把旧版重写时丢掉的图片、文件的编号补回消息里。
func restoreAttached(messages []brain.ChatMessage, pictures, files string) error {
	if err := restorePictures(messages, pictures); err != nil || files == "" {
		return err
	}
	var sent []brain.FileAttachment
	if err := json.Unmarshal([]byte(files), &sent); err != nil {
		return fmt.Errorf("文件的编号解不开: %w", err)
	}
	for i := range messages { // 发了文件的总是主人开口的那一句
		if message := &messages[i]; message.Role == brain.RoleUser && !message.Synthetic {
			message.Files = sent
			return nil
		}
	}
	return nil
}

// restorePictures 把旧版重写时丢掉的图片编号补回消息里：只有第一张的那句，照 pictures 列补全；对不上的（第一张不是同一张）不动。
func restorePictures(messages []brain.ChatMessage, column string) error {
	if column == "" {
		return nil
	}
	var pictures []brain.Attachment
	if err := json.Unmarshal([]byte(column), &pictures); err != nil {
		return fmt.Errorf("图片的编号解不开: %w", err)
	}
	for i := range messages {
		if message := &messages[i]; len(pictures) > 0 && len(message.Attachments) == 0 && message.Attachment == pictures[0].ID {
			message.Attachments = pictures
			return nil
		}
	}
	return nil
}

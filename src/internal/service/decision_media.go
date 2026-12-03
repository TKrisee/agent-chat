package service

import "database/sql"

// Keep decision media bound to the same operator-visible message scope used
// by the transcript and the attachment download and preview endpoints.
const operatorMessageRoomSQL = `m.room_id IS NOT NULL AND ((m.room_id LIKE 'dm:%' AND (m.sender='operator' OR m.recipient='operator'))
	OR (m.room_id='group:'||m.project_id AND EXISTS (SELECT 1 FROM projects p WHERE p.id=m.project_id)))`

func operatorVisibleMessageAttachments(tx *sql.Tx, message string) ([]AttachmentRef, error) {
	return querySlice(tx, `SELECT DISTINCT a.id,a.name,a.media_type
		FROM message_attachments link JOIN attachments a ON a.id=link.attachment_id
		JOIN messages m ON m.id=link.message_id
		WHERE m.id=? AND `+operatorMessageRoomSQL+` ORDER BY a.id`, func(rows *sql.Rows) (AttachmentRef, error) {
		var a AttachmentRef
		err := rows.Scan(&a.ID, &a.Name, &a.MediaType)
		a.URL = "/api/attachments/" + a.ID
		return a, err
	}, message)
}

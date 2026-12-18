package connector

import (
	"github.com/ai-daming/clickvibe/apps/standalone/internal/dialog"
)

type message = dialog.Message
type draft = dialog.Draft
type Duplicate = dialog.Duplicate
type Attachment = dialog.Attachment
type DraftView = dialog.DraftView

const maxAttachments = dialog.MaxAttachments

var validAttachmentName = dialog.ValidAttachmentName
var previewImage = dialog.PreviewImage
var validateIssueDraft = dialog.ValidateIssueDraft
var statusText = dialog.StatusText
var clipRunes = dialog.ClipRunes

const webMaterialBytes = dialog.WebMaterialBytes
const fsMaterialBytes = dialog.FsMaterialBytes

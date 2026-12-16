package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"slices"

	"github.com/abhinavxd/libredesk/internal/attachment"
	amodels "github.com/abhinavxd/libredesk/internal/auth/models"
	"github.com/abhinavxd/libredesk/internal/envelope"
	"github.com/abhinavxd/libredesk/internal/image"
	mmodels "github.com/abhinavxd/libredesk/internal/media/models"
	"github.com/abhinavxd/libredesk/internal/stringutil"
	"github.com/google/uuid"
	"github.com/valyala/fasthttp"
	"github.com/volatiletech/null/v9"
	"github.com/zerodha/fastglue"
)

// handleMediaUpload handles media uploads.
func handleMediaUpload(r *fastglue.Request) error {
	var (
		app     = r.Context.(*App)
		cleanUp = false
	)

	form, err := r.RequestCtx.MultipartForm()
	if err != nil {
		app.lo.Error("error parsing form data.", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, app.i18n.Ts("globals.messages.errorParsing", "name", "{globals.terms.request}"), nil, envelope.GeneralError)
	}

	files, ok := form.File["files"]
	if !ok || len(files) == 0 {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, app.i18n.Ts("globals.messages.notFound", "name", "{globals.terms.file}"), nil, envelope.InputError)
	}

	fileHeader := files[0]
	file, err := fileHeader.Open()
	if err != nil {
		app.lo.Error("error reading uploaded file", "error", err)
		return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, app.i18n.Ts("globals.messages.errorReading", "name", "{globals.terms.file}"), nil, envelope.GeneralError)
	}
	defer file.Close()

	// Inline?
	var disposition = null.StringFrom(attachment.DispositionAttachment)
	inline, ok := form.Value["inline"]
	if ok && len(inline) > 0 && inline[0] == "true" {
		disposition = null.StringFrom(attachment.DispositionInline)
	}

	// Linked model?
	var linkedModel string
	model, ok := form.Value["linked_model"]
	if ok && len(model) > 0 {
		linkedModel = model[0]
	}

	// Sanitize filename.
	srcFileName := stringutil.SanitizeFilename(fileHeader.Filename)
	srcContentType := fileHeader.Header.Get("Content-Type")
	srcFileSize := fileHeader.Size
	srcExt := strings.TrimPrefix(strings.ToLower(filepath.Ext(srcFileName)), ".")

	// Check if file is empty
	if srcFileSize == 0 {
		app.lo.Error("error: uploaded file is empty (0 bytes)")
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, app.i18n.T("media.fileEmpty"), nil, envelope.InputError)
	}

	// Check file size
	consts := app.consts.Load().(*constants)
	if bytesToMegabytes(srcFileSize) > float64(consts.MaxFileUploadSizeMB) {
		app.lo.Error("error: uploaded file size is larger than max allowed", "size", bytesToMegabytes(srcFileSize), "max_allowed", consts.MaxFileUploadSizeMB)
		return r.SendErrorEnvelope(
			fasthttp.StatusRequestEntityTooLarge,
			app.i18n.Ts("media.fileSizeTooLarge", "size", fmt.Sprintf("%dMB", consts.MaxFileUploadSizeMB)),
			nil,
			envelope.GeneralError,
		)
	}

	if !slices.Contains(consts.AllowedUploadFileExtensions, "*") && !slices.Contains(consts.AllowedUploadFileExtensions, srcExt) {
		return r.SendErrorEnvelope(fasthttp.StatusBadRequest, app.i18n.T("media.fileTypeNotAllowed"), nil, envelope.InputError)
	}

	// Delete files on any error.
	var uuid = uuid.New()
	thumbName := image.ThumbPrefix + uuid.String()
	defer func() {
		if cleanUp {
			app.media.Delete(uuid.String())
			app.media.Delete(thumbName)
		}
	}()

	// Generate and upload thumbnail and store image dimensions in the media meta.
	var meta = []byte("{}")
	if slices.Contains(image.Exts, srcExt) {
		file.Seek(0, 0)
		thumbFile, err := image.CreateThumb(image.DefThumbSize, file)
		if err != nil {
			app.lo.Error("error creating thumb image", "error", err)
			return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, app.i18n.Ts("globals.messages.errorCreating", "name", "{globals.terms.thumbnail}"), nil, envelope.GeneralError)
		}
		thumbName, _, err = app.media.Upload(thumbName, srcContentType, thumbFile)
		if err != nil {
			return sendErrorEnvelope(r, err)
		}

		// Store image dimensions in media meta, storing dimensions for image previews in future.
		file.Seek(0, 0)
		width, height, err := image.GetDimensions(file)
		if err != nil {
			cleanUp = true
			app.lo.Error("error getting image dimensions", "error", err)
			return r.SendErrorEnvelope(fasthttp.StatusInternalServerError, app.i18n.Ts("globals.messages.errorUploading", "name", "{globals.terms.media}"), nil, envelope.GeneralError)
		}
		meta, _ = json.Marshal(map[string]interface{}{
			"width":  width,
			"height": height,
		})
	}

	// Reset ptr.
	file.Seek(0, 0)

	// Override content type after upload (in case it was detected incorrectly).
	_, srcContentType, err = app.media.Upload(uuid.String(), srcContentType, file)
	if err != nil {
		cleanUp = true
		app.lo.Error("error uploading file", "error", err)
		return sendErrorEnvelope(r, err)
	}

	// Insert in DB.
	media, err := app.media.Insert(disposition, srcFileName, srcContentType, "" /**content_id**/, null.NewString(linkedModel, linkedModel != ""), uuid.String(), null.Int{} /**model_id**/, int(srcFileSize), meta)
	if err != nil {
		cleanUp = true
		app.lo.Error("error inserting metadata into database", "error", err)
		return sendErrorEnvelope(r, err)
	}
	return r.SendEnvelope(media)
}

// handleServeMedia serves uploaded media.
// Supports both authenticated access (with permission checks) and signed URL access (no permission checks).
func handleServeMedia(r *fastglue.Request) error {
	var (
		app  = r.Context.(*App)
		uuid = r.RequestCtx.UserValue("uuid").(string)
		authMethod = r.RequestCtx.UserValue("auth_method")
	)

	// If accessed via signed URL, skip permission checks and serve file directly.
	if authMethod == "signed_url" {
		return serveMediaFile(r, app, uuid, nil)
	}

	// Session/API key authenticated - perform full permission check.
	auser := r.RequestCtx.UserValue("user").(amodels.User)

	user, err := app.user.GetAgent(auser.ID, "")
	if err != nil {
		return sendErrorEnvelope(r, err)
	}

	// Fetch media from DB.
	media, err := getMediaByUUID(app, uuid)
	if err != nil {
		return sendErrorEnvelope(r, err)
	}

	// Check if the user has permission to access the linked model.
	allowed, err := app.authz.EnforceMediaAccess(user, media.Model.String)
	if err != nil {
		return sendErrorEnvelope(r, err)
	}

	// For messages, check access to the conversation this message is part of.
	// Skip this check if ModelID is not valid (e.g., inline images uploaded before message is sent).
	if media.Model.String == "messages" && media.ModelID.Valid {
		conversation, err := app.conversation.GetConversationByMessageID(media.ModelID.Int)
		if err != nil {
			return sendErrorEnvelope(r, err)
		}
		allowed, err = app.authz.EnforceConversationAccess(user, conversation)
		if err != nil {
			return sendErrorEnvelope(r, err)
		}
	}

	if !allowed {
		return r.SendErrorEnvelope(http.StatusUnauthorized, app.i18n.Ts("globals.messages.denied", "name", "{globals.terms.permission}"), nil, envelope.UnauthorizedError)
	}

	return serveMediaFile(r, app, uuid, &media)
}

// serveMediaFile serves the actual file content based on the storage provider.
// If media is nil, it will be fetched from DB.
func serveMediaFile(r *fastglue.Request, app *App, uuid string, media *mmodels.Media) error {
	// Fetch media metadata from DB if not provided.
	if media == nil {
		m, err := getMediaByUUID(app, uuid)
		if err != nil {
			return sendErrorEnvelope(r, err)
		}
		media = &m
	}

	consts := app.consts.Load().(*constants)
	switch consts.UploadProvider {
	case "fs":
		// Normalise the stored type, older rows hold it exactly as the client sent it.
		contentType := normalizeContentType(media.ContentType)
		disposition := mediaDisposition(contentType)

		r.RequestCtx.Response.Header.Set("Content-Type", contentType)
		r.RequestCtx.Response.Header.Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": media.Filename}))
		r.RequestCtx.Response.Header.Set("X-Content-Type-Options", "nosniff")
		// Anything served as a download (SVG and other XML types, HTML, ...) is sandboxed so it
		// can never run script on the app origin. Inline types (images, video, audio, PDF) run none.
		if disposition == "attachment" {
			r.RequestCtx.Response.Header.Set("Content-Security-Policy", "sandbox")
		}

		uploadPath := ko.String("upload.fs.upload_path")
		fileName := uuid
		if strings.HasPrefix(uuid, image.ThumbPrefix) {
			fileName = ensureThumb(app, uploadPath, uuid, media)
		}
		fasthttp.ServeFile(r.RequestCtx, filepath.Join(uploadPath, fileName))
	case "s3":
		r.RequestCtx.Redirect(app.media.GetURL(uuid, media.ContentType, media.Filename), http.StatusFound)
	}
	return nil
}

// normalizeContentType returns the lowercased type/subtype of a Content-Type value, or
// application/octet-stream if it does not parse.
func normalizeContentType(contentType string) string {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if (err != nil && !errors.Is(err, mime.ErrInvalidMediaParameter)) || !strings.Contains(mediaType, "/") {
		return "application/octet-stream"
	}
	return mediaType
}

// mediaDisposition returns inline for images, video, audio and PDF. XML based types such as
// SVG can run scripts and are always attachments.
func mediaDisposition(contentType string) string {
	if strings.HasSuffix(contentType, "+xml") {
		return "attachment"
	}
	if strings.HasPrefix(contentType, "image/") || strings.HasPrefix(contentType, "video/") ||
		strings.HasPrefix(contentType, "audio/") || contentType == "application/pdf" {
		return "inline"
	}
	return "attachment"
}

// ensureThumb returns the stored file name to serve for a thumbnail request. Thumbnails are
// created at upload time, but a few attachments end up without one, which shows as a broken
// image in the UI. If the thumbnail is missing it is generated from the original and stored.
// If that is not possible the original is served instead, so the <img> still renders.
func ensureThumb(app *App, uploadPath, thumbName string, media *mmodels.Media) string {
	if _, err := os.Stat(filepath.Join(uploadPath, thumbName)); err == nil {
		return thumbName
	}
	blob, err := app.media.GetBlob(media.UUID)
	if err != nil {
		app.lo.Error("error reading original for missing thumbnail", "media_uuid", media.UUID, "error", err)
		return media.UUID
	}
	thumb, err := image.CreateThumb(image.DefThumbSize, bytes.NewReader(blob))
	if err != nil {
		app.lo.Warn("error generating missing thumbnail, serving original", "media_uuid", media.UUID, "error", err)
		return media.UUID
	}
	if _, _, err := app.media.Upload(thumbName, media.ContentType, thumb); err != nil {
		app.lo.Error("error storing generated thumbnail", "media_uuid", media.UUID, "error", err)
		return media.UUID
	}
	return thumbName
}

// bytesToMegabytes converts bytes to megabytes.
func bytesToMegabytes(bytes int64) float64 {
	return float64(bytes) / 1024 / 1024
}

// getMediaByUUID fetches media metadata from DB, handling thumbnail prefix.
func getMediaByUUID(app *App, uuid string) (mmodels.Media, error) {
	return app.media.Get(0, strings.TrimPrefix(uuid, image.ThumbPrefix))
}

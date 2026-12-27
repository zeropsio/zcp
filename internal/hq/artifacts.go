package hq

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"time"
)

// ArtifactFile is one file of an artifact, Path its place within it.
type ArtifactFile struct {
	Path  string
	Bytes []byte
}

// Artifact is a set of files published at a link anyone who holds it can open.
type Artifact struct {
	ID        string    `json:"id"`
	URL       string    `json:"url"`
	Title     string    `json:"title"`
	ExpiresAt time.Time `json:"expiresAt"`
	maker     LinkMaker
}

// LinkMaker says whether this Mate made a link, and so can change or end it.
type LinkMaker uint8

const (
	MakerUnknown LinkMaker = iota
	MadeByThisMate
	MadeByAnother
)

// Maker is who made the link; the zero value is not known.
func (a Artifact) Maker() LinkMaker { return a.maker }

// ArtifactUpload is what goes to a link. Source and Version say what it was
// made of; an empty field is not sent.
type ArtifactUpload struct {
	Title, Source, Version string
	Files                  []ArtifactFile
}

// UploadError means zcp has no link for an upload that HQ confirmed or may have applied.
type UploadError struct {
	cause     error
	confirmed bool
}

func (e *UploadError) Error() string   { return e.cause.Error() }
func (e *UploadError) Unwrap() error   { return e.cause }
func (e *UploadError) Confirmed() bool { return e.confirmed }

// neverReached reports whether a call failed before HQ had a connection to it,
// so HQ did nothing.
func neverReached(err error) bool {
	var noAnswer *NoAnswerError
	var dial *net.OpError
	return errors.As(err, &noAnswer) && !noAnswer.Connected ||
		errors.As(err, &dial) && dial.Op == "dial"
}

// PublishArtifact publishes upload at a link of the Mate's application, or at
// the one its Source already has. HQ's refusals come back as *RefusedError.
func (c Client) PublishArtifact(ctx context.Context, upload ArtifactUpload) (Artifact, error) {
	return c.uploadArtifact(ctx, http.MethodPost, "/api/mate/artifacts", "publish an artifact", upload)
}

// UpdateArtifact puts files in place of what an artifact this Mate published
// holds, at the same link, and starts its 90 days anew. No files leave the
// files, and an empty title the title.
func (c Client) UpdateArtifact(ctx context.Context, id string, upload ArtifactUpload) (Artifact, error) {
	return c.uploadArtifact(ctx, http.MethodPut, "/api/mate/artifacts/"+url.PathEscape(id), "update an artifact", upload)
}

func (c Client) uploadArtifact(ctx context.Context, method, path, op string, upload ArtifactUpload) (Artifact, error) {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for _, field := range [][2]string{{"title", upload.Title}, {"source", upload.Source}, {"version", upload.Version}} {
		if field[1] == "" {
			continue
		}
		if err := form.WriteField(field[0], field[1]); err != nil {
			return Artifact{}, fmt.Errorf("%s: %w", op, err)
		}
	}
	for _, file := range upload.Files {
		part, err := form.CreateFormFile("file", file.Path)
		if err != nil {
			return Artifact{}, fmt.Errorf("%s: %w", op, err)
		}
		if _, err := part.Write(file.Bytes); err != nil {
			return Artifact{}, fmt.Errorf("%s: %w", op, err)
		}
	}
	if err := form.Close(); err != nil {
		return Artifact{}, fmt.Errorf("%s: %w", op, err)
	}
	var answer struct {
		Artifact struct {
			Artifact
			MateProjectID string `json:"mateProjectId"`
			CreatedBy     string `json:"createdBy"`
		} `json:"artifact"`
	}
	// HQ writes the link before it answers. Repeating an upload can make a second link.
	status, _, err := c.call.sendOnce(ctx, method, path, c.authorization(), form.FormDataContentType(), body.Bytes(), &answer)
	if err == nil && answer.Artifact.URL == "" {
		err = errors.New("HQ returned no link")
	}
	if err != nil {
		switch {
		case neverReached(err):
		case status == http.StatusOK || status == http.StatusCreated:
			err = &UploadError{cause: err, confirmed: true}
		case status >= http.StatusBadRequest && status < http.StatusInternalServerError:
			var refused *RefusedError
			if !errors.As(err, &refused) {
				err = &RefusedError{Status: status}
			}
		case status != 0 || IsUnavailable(err):
			err = &UploadError{cause: err}
		}
		return Artifact{}, fmt.Errorf("%s: %w", op, err)
	}
	link := answer.Artifact
	// A page published again goes to its live link, which keeps its first maker.
	switch {
	case link.MateProjectID == "" && link.CreatedBy == "":
		link.maker = MakerUnknown
	case link.MateProjectID == c.ProjectID():
		link.maker = MadeByThisMate
	default:
		link.maker = MadeByAnother
	}
	return link.Artifact, nil
}

// WithdrawArtifact ends the link of an artifact this Mate published.
func (c Client) WithdrawArtifact(ctx context.Context, id string) error {
	if err := c.call.json(ctx, http.MethodDelete, "/api/mate/artifacts/"+url.PathEscape(id), c.authorization(), nil, nil); err != nil {
		return fmt.Errorf("withdraw an artifact: %w", err)
	}
	return nil
}

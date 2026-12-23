package hq

import (
	"bytes"
	"context"
	"fmt"
	"mime/multipart"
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
}

// PublishArtifact publishes files at a link of the Mate's application. HQ's
// refusals come back as *RefusedError.
func (c Client) PublishArtifact(ctx context.Context, title string, files []ArtifactFile) (Artifact, error) {
	return c.uploadArtifact(ctx, http.MethodPost, "/api/mate/artifacts", "publish an artifact", title, files)
}

// UpdateArtifact puts files in place of what an artifact this Mate published
// holds, at the same link, and starts its 90 days anew. No files leave the
// files, and an empty title the title.
func (c Client) UpdateArtifact(ctx context.Context, id, title string, files []ArtifactFile) (Artifact, error) {
	return c.uploadArtifact(ctx, http.MethodPut, "/api/mate/artifacts/"+url.PathEscape(id), "update an artifact", title, files)
}

func (c Client) uploadArtifact(ctx context.Context, method, path, op, title string, files []ArtifactFile) (Artifact, error) {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if title != "" {
		if err := form.WriteField("title", title); err != nil {
			return Artifact{}, fmt.Errorf("%s: %w", op, err)
		}
	}
	for _, file := range files {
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
		Artifact Artifact `json:"artifact"`
	}
	if err := c.call.send(ctx, method, path, c.authorization(), form.FormDataContentType(), body.Bytes(), &answer); err != nil {
		return Artifact{}, fmt.Errorf("%s: %w", op, err)
	}
	if answer.Artifact.URL == "" {
		return Artifact{}, fmt.Errorf("%s: HQ returned no link", op)
	}
	return answer.Artifact, nil
}

// WithdrawArtifact ends the link of an artifact this Mate published.
func (c Client) WithdrawArtifact(ctx context.Context, id string) error {
	if err := c.call.json(ctx, http.MethodDelete, "/api/mate/artifacts/"+url.PathEscape(id), c.authorization(), nil, nil); err != nil {
		return fmt.Errorf("withdraw an artifact: %w", err)
	}
	return nil
}

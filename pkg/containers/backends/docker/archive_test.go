package docker

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/taubyte/tau/pkg/containers/core"
)

const savedID = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// AN IMAGE IS SAVED BY ITS ID, so its archive names no reference, and a load names
// what the daemon says it loaded.
func TestAnImageIsSavedByItsIdAndNamedWhenLoaded(t *testing.T) {
	var saved, tagged, loaded []string
	backend, _ := newFakeDaemonBackend(t, map[string]http.HandlerFunc{
		"GET /images/built:1/json": imageJSON(t, savedID),
		"GET /images/get": func(w http.ResponseWriter, r *http.Request) {
			saved = r.URL.Query()["names"]
			io.WriteString(w, "the archive")
		},
		"POST /images/load": func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			loaded = append(loaded, string(body), r.URL.Query().Get("quiet"))
			jsonBody(`{"stream":"Loaded image ID: `+savedID+`\n"}`+"\n"+`{"stream":"Loaded image: other:1\n"}`)(w, r)
		},
		"POST /images/" + savedID + "/tag": func(w http.ResponseWriter, r *http.Request) {
			tagged = append(tagged, r.URL.Query().Get("repo")+":"+r.URL.Query().Get("tag"))
			w.WriteHeader(http.StatusCreated)
		},
	})
	ctx := t.Context()

	archive, err := backend.Image("built:1").Save(ctx)
	require.NoError(t, err)
	body, err := io.ReadAll(archive)
	require.NoError(t, err)
	require.NoError(t, archive.Close())
	assert.Equal(t, "the archive", string(body))
	assert.Equal(t, []string{savedID}, saved, "the archive names the image by its id")

	require.NoError(t, backend.Image("registry.tau.invalid/kept:latest").Load(ctx, strings.NewReader("the archive")))
	assert.Equal(t, []string{"the archive", "1"}, loaded)
	assert.Equal(t, []string{"registry.tau.invalid/kept:latest"}, tagged, "the first image loaded is given the name")
}

func TestAnImageLoadNamesWhatItWasToldItLoaded(t *testing.T) {
	for answer, want := range map[string]string{
		`{"stream":"Loaded image: shop:1\n"}`:                   "shop:1",
		`{"status":"Loaded image ID: sha256:aa"}` + "\n" + `{}`: "sha256:aa",
		"not json\n" + `{"stream":"Loaded image ID: x\n"}`:      "x",
	} {
		loaded, err := loadedImage(strings.NewReader(answer))
		require.NoError(t, err)
		assert.Equal(t, want, loaded)
	}
	for answer, want := range map[string]string{
		`{"stream":"nothing\n"}`:                 "loaded no image",
		`{"error":"bad archive"}`:                "docker load failed: bad archive",
		`{"errorDetail":{"message":"no space"}}`: "docker load failed: no space",
		strings.Repeat("x", bufioMaxTokenSize+1): "failed to read load response",
	} {
		_, err := loadedImage(strings.NewReader(answer))
		assert.ErrorContains(t, err, want)
	}
}

// bufioMaxTokenSize is the longest line a bufio.Scanner reads.
const bufioMaxTokenSize = 64 * 1024

func TestAnImageSaveOrLoadTheDaemonRefusesSaysWhich(t *testing.T) {
	backend, _ := newFakeDaemonBackend(t, map[string]http.HandlerFunc{
		"GET /images/built/json": imageJSON(t, savedID),
		"POST /images/load":      jsonBody(`{"error":"bad archive"}`),
	})
	ctx := t.Context()

	_, err := backend.Image("missing").Save(ctx)
	assert.ErrorContains(t, err, "failed to inspect image missing")
	_, err = backend.Image("built").Save(ctx)
	assert.ErrorContains(t, err, "failed to save image built")
	assert.ErrorContains(t, backend.Image("x").Load(ctx, strings.NewReader("")), "docker load failed: bad archive")

	tagless, _ := newFakeDaemonBackend(t, map[string]http.HandlerFunc{
		"POST /images/load": jsonBody(`{"stream":"Loaded image ID: ` + savedID + `\n"}`),
	})
	assert.ErrorContains(t, tagless.Image("x").Load(ctx, strings.NewReader("")), "failed to name the image loaded as x")
	refused, _ := newFakeDaemonBackend(t, nil)
	assert.ErrorContains(t, refused.Image("x").Load(ctx, strings.NewReader("")), "failed to load image x")

	none := &Backend{}
	_, err = none.Image("x").Save(ctx)
	assert.ErrorContains(t, err, "not initialized")
	assert.ErrorContains(t, none.Image("x").Load(ctx, strings.NewReader("")), "not initialized")
}

// A BUILD IS GIVEN ITS STAGE AND ITS ARGUMENTS, and what it says as it runs goes
// to its output.
func TestABuildIsGivenItsTargetAndArgsAndSaysWhatItDoes(t *testing.T) {
	var target string
	var args map[string]*string
	backend, _ := newFakeDaemonBackend(t, map[string]http.HandlerFunc{
		"POST /build": func(w http.ResponseWriter, r *http.Request) {
			target = r.URL.Query().Get("target")
			require.NoError(t, json.Unmarshal([]byte(r.URL.Query().Get("buildargs")), &args))
			jsonBody(`{"stream":"Step 1/2 : FROM scratch\n"}`+"\n"+`{"aux":{}}`+"\n"+`{"stream":"done\n"}`)(w, r)
		},
	})
	var out bytes.Buffer
	require.NoError(t, backend.Image("built").Build(t.Context(), &core.DockerfileBuild{
		Context: strings.NewReader(""),
		Target:  "serve",
		Args:    map[string]string{"GREETING": "hello", "EMPTY": ""},
		Output:  &out,
	}))
	assert.Equal(t, "serve", target)
	require.Len(t, args, 2)
	assert.Equal(t, "hello", *args["GREETING"])
	assert.Equal(t, "", *args["EMPTY"])
	assert.Equal(t, "Step 1/2 : FROM scratch\ndone\n", out.String())
}

// A FROM IS EXPANDED WITH THE BUILD'S ARGUMENTS before it is pinned, as the
// daemon would expand it: a given argument over the ARG's default.
func TestPinExpandsAFromWithTheBuildsArguments(t *testing.T) {
	backend, _ := newFakeDaemonBackend(t, map[string]http.HandlerFunc{
		"GET /images/alpine:3/json":   imageJSON(t, "sha256:aaa"),
		"GET /images/busybox:1/json":  imageJSON(t, "sha256:bbb"),
		"GET /images/busybox:3/json":  imageJSON(t, "sha256:ccc"),
		"GET /images/alpine:new/json": imageJSON(t, "sha256:ddd"),
	})
	dockerfile := "ARG BASE=busybox\nARG TAG=1\nFROM ${BASE}:${TAG}\n"

	pinned, err := backend.pin(t.Context(), []byte(dockerfile), nil)
	require.NoError(t, err)
	assert.Equal(t, "ARG BASE=busybox\nARG TAG=1\nFROM sha256:bbb\n", string(pinned))

	pinned, err = backend.pin(t.Context(), []byte(dockerfile), map[string]string{"TAG": "3"})
	require.NoError(t, err)
	assert.Equal(t, "ARG BASE=busybox\nARG TAG=1\nFROM sha256:ccc\n", string(pinned))

	pinned, err = backend.pin(t.Context(), []byte("ARG BASE\nARG TAG=${BASE}\nFROM alpine:${TAG}\n"), map[string]string{"BASE": "3", "UNUSED": "x"})
	require.NoError(t, err)
	assert.Equal(t, "ARG BASE\nARG TAG=${BASE}\nFROM sha256:aaa\n", string(pinned), "a default is expanded with the arguments given before it")

	pinned, err = backend.pin(t.Context(), []byte("ARG TAG=old\nFROM alpine:${TAG}\n"), map[string]string{"TAG": "new"})
	require.NoError(t, err)
	assert.Equal(t, "ARG TAG=old\nFROM sha256:ddd\n", string(pinned))
}

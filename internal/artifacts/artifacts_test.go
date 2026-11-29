package artifacts

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
)

func TestIDRoundTrip(t *testing.T) {
	secret := []byte("s3cret")
	id := MakeID(secret, "abc_cat.png")
	key, err := ParseID(secret, id)
	if err != nil || key != "abc_cat.png" {
		t.Fatalf("ParseID = %q, %v", key, err)
	}
	if _, err := ParseID([]byte("other"), id); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("wrong secret: %v", err)
	}
	for _, bad := range []string{"", "nodot", "zz.abc", "0123456789abcdef.", "0123456789abcdef.!!"} {
		if _, err := ParseID(secret, bad); !errors.Is(err, ErrMalformedID) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
}

type fakeObjects struct {
	data    map[string][]byte
	deleted []string
}

func (f *fakeObjects) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	b, ok := f.data[*in.Key]
	if !ok {
		return nil, errors.New("NoSuchKey")
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(b))}, nil
}

func (f *fakeObjects) DeleteObject(_ context.Context, in *s3.DeleteObjectInput, _ ...func(*s3.Options)) (*s3.DeleteObjectOutput, error) {
	f.deleted = append(f.deleted, *in.Key)
	return &s3.DeleteObjectOutput{}, nil
}

func TestStoreGetDelete(t *testing.T) {
	secret := []byte("k")
	f := &fakeObjects{data: map[string][]byte{"a.png": []byte("12345")}}
	s := &Store{secret: secret, bucket: "uploads", api: f}
	ctx := context.Background()
	b, err := s.Get(ctx, MakeID(secret, "a.png"), 10)
	if err != nil || string(b) != "12345" {
		t.Fatalf("Get = %q, %v", b, err)
	}
	if _, err := s.Get(ctx, MakeID(secret, "a.png"), 4); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("limit: %v", err)
	}
	if _, err := s.Get(ctx, MakeID([]byte("x"), "a.png"), 10); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("forged id: %v", err)
	}
	if err := s.Delete(ctx, MakeID(secret, "a.png")); err != nil || len(f.deleted) != 1 || f.deleted[0] != "a.png" {
		t.Fatalf("Delete: %v %v", err, f.deleted)
	}
	if DataURI("image/png", []byte("hi")) != "data:image/png;base64,aGk=" {
		t.Fatal("DataURI")
	}
}

package ledger

import (
	"bytes"
	"context"
	"testing"
)

func TestUploadBlobRoundTrip(t *testing.T) {
	u := UploadBlob{FileSize: 123456, FileSHA256: Sum([]byte("level")), Name: "Ghost House \U0001F344"}
	u.MetaBinary[0], u.MetaBinary[43] = 7, 9

	b := u.Encode()
	if len(b) != UploadBlobSize || b[0] != 1 {
		t.Fatalf("blob: %d bytes, version %d", len(b), b[0])
	}

	// * fixed layout: size at 4, hash at 8, meta at 40, name (UTF-16BE) at 84
	if b[4] != 0 || b[5] != 1 || b[6] != 0xe2 || b[7] != 0x40 || !bytes.Equal(b[8:40], u.FileSHA256[:]) || b[40] != 7 || b[83] != 9 || b[84] != 0 || b[85] != 'G' {
		t.Fatalf("layout: %x", b)
	}

	got, err := DecodeUploadBlob(b)
	if err != nil || got != u {
		t.Fatalf("decode: %+v %v", got, err)
	}

	// * a long name is cut to 32 units, NULs are dropped
	long := UploadBlob{Name: "a\x00bcdefghijklmnopqrstuvwxyz0123456789"}
	if got, err := DecodeUploadBlob(long.Encode()); err != nil || len([]rune(got.Name)) != 32 || got.Name[:3] != "abc" {
		t.Fatalf("long name: %q %v", got.Name, err)
	}

	// * not blobs
	bad := append([]byte(nil), b...)
	bad[1] = 1

	for _, x := range [][]byte{b[:147], bad, append([]byte{2}, b[1:]...)} {
		if _, err := DecodeUploadBlob(x); err == nil {
			t.Fatalf("accepted %d bytes starting %d %d", len(x), x[0], x[1])
		}
	}
}

type blobPeer struct{ blobs map[[32]byte][]byte }

func (p blobPeer) Heads(context.Context) ([]Head, error)                         { return nil, nil }
func (p blobPeer) Entries(context.Context, uint16, int64, int64) ([]byte, error) { return nil, nil }
func (p blobPeer) Blocks(context.Context, uint16, int64, int64) ([]byte, error)  { return nil, nil }
func (p blobPeer) Blob(_ context.Context, sum [32]byte) ([]byte, error) {
	if b, ok := p.blobs[sum]; ok {
		return b, nil
	}

	return nil, context.DeadlineExceeded
}

func TestFetchBlobsKeepsOnlyUploadBlobs(t *testing.T) {
	st, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	good := UploadBlob{Name: "ok"}.Encode()
	mii := make([]byte, MiiSize) // not a Mii (no BPFC): not kept
	peer := blobPeer{blobs: map[[32]byte][]byte{Sum(good): good, Sum(mii): mii}}

	if n := st.FetchBlobs(context.Background(), peer, [][32]byte{Sum(good), Sum(mii), Sum([]byte("missing"))}); n != 1 {
		t.Fatalf("kept %d, want 1", n)
	}

	if _, ok := st.Blob(Sum(good)); !ok {
		t.Fatal("the upload blob was not kept")
	}

	if _, ok := st.Blob(Sum(mii)); ok {
		t.Fatal("a blob that is not an upload blob was kept")
	}

	// * held already: not asked for again
	if n := st.FetchBlobs(context.Background(), blobPeer{}, [][32]byte{Sum(good)}); n != 0 {
		t.Fatalf("kept %d", n)
	}
}

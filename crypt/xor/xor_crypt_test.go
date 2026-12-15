package xor

import (
	"bytes"
	"io/ioutil"
	"testing"
	"testing/iotest"
)

func TestNewCrypt(t *testing.T) {
	buf := &bytes.Buffer{}
	c := NewCrypt(544141)
	en := c.NewEncoder(buf)
	de := c.NewDecoder(buf)

	en.Write([]byte("abcdefg"))
	t.Log(buf.Bytes())

	bs, _ := ioutil.ReadAll(de)
	t.Log(string(bs))
}

// TestDecoderDecryptsDataReturnedWithError 验证与错误一起读到的数据同样被解密，
// 否则调用方拿到的是密文，而且密钥流错位，后续数据全部解错。
func TestDecoderDecryptsDataReturnedWithError(t *testing.T) {
	want := []byte("hello, tunnel")
	buf := &bytes.Buffer{}
	c := NewCrypt(544141)
	if _, err := c.NewEncoder(buf).Write(want); err != nil {
		t.Fatalf("encode: %v", err)
	}

	de := c.NewDecoder(iotest.DataErrReader(buf))
	got, err := ioutil.ReadAll(de)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("decoded %q, want %q", got, want)
	}
}

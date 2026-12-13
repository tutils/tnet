package common

import (
	"io"
)

// Copy 从 r 读取数据并交给 fn 打包发送，直到 r 读取失败
func Copy(r io.Reader, fn func(data []byte) error) error {
	var err error
	buf := make([]byte, maxChunkSize)
	for {
		nr, er := r.Read(buf)
		if nr > 0 {
			if ew := fn(buf[:nr]); ew != nil {
				err = ew
				break
			}
		}
		if er != nil {
			if er != io.EOF {
				err = er
			}
			break
		}
	}
	return err
}

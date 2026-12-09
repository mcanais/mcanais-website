package qrcode

import (
    qrcode2 "github.com/skip2/go-qrcode"
)

func Generate(data string) ([]byte, error) {
	return qrcode2.Encode(data, qrcode2.Medium, 256)
}

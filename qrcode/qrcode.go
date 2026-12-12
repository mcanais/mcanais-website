package qrcode

import (
    qrcode2 "github.com/skip2/go-qrcode"
)

// TODO: do this shit myself
// Frame qr codes!!

func Generate(data string) ([]byte, error) {
	return qrcode2.Encode(data, qrcode2.Medium, 256)
}

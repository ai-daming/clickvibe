package intakemedia

import (
	"bytes"
	"fmt"
	"image"
	"image/draw"
	"image/png"

	_ "image/gif"
	_ "image/jpeg"
)

func readImage(data []byte, mime string, query Query, name string) (Result, error) {
	config, _, configErr := image.DecodeConfig(bytes.NewReader(data))
	if configErr != nil {
		return Result{}, &Error{Phase: "decode", Cause: sanitize(configErr.Error())}
	}
	if config.Width*config.Height > maxDecodePixels {
		return Result{}, &Error{Phase: "decode", Cause: fmt.Sprintf("image exceeds %d pixels", maxDecodePixels)}
	}
	source, _, decodeErr := image.Decode(bytes.NewReader(data))
	if decodeErr != nil {
		return Result{}, &Error{Phase: "decode", Cause: sanitize(decodeErr.Error())}
	}
	if query.Region == nil {
		return Result{Kind: KindImage, MIME: mime, Data: data, Locator: name}, nil
	}
	region := query.Region
	if region.X+region.Width > config.Width || region.Y+region.Height > config.Height {
		return Result{}, &Error{Phase: "region", Cause: fmt.Sprintf("region %d,%d+%dx%d exceeds image %dx%d", region.X, region.Y, region.Width, region.Height, config.Width, config.Height)}
	}
	crop := image.NewRGBA(image.Rect(0, 0, region.Width, region.Height))
	draw.Draw(crop, crop.Bounds(), source, image.Point{X: region.X, Y: region.Y}, draw.Src)
	var encoded bytes.Buffer
	if encodeErr := png.Encode(&encoded, crop); encodeErr != nil {
		return Result{}, &Error{Phase: "encode", Cause: sanitize(encodeErr.Error())}
	}
	return Result{
		Kind:    KindImage,
		MIME:    mimePNG,
		Data:    encoded.Bytes(),
		Locator: fmt.Sprintf("%s#px=%d,%d+%dx%d", name, region.X, region.Y, region.Width, region.Height),
		Partial: true,
		Unread:  []string{fmt.Sprintf("pixels outside %d,%d+%dx%d were not included", region.X, region.Y, region.Width, region.Height)},
	}, nil
}

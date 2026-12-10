package hscore

import (
	"archive/zip"
	"bytes"
	"io"
	"net/http"
)

func GetMultipartFormValue(request *http.Request, key string) string {
	values, ok := request.MultipartForm.Value[key]
	if !ok || len(values) == 0 {
		return ""
	}

	return values[0]
}

func GetMultipartFormFile(request *http.Request, key string) []byte {
	files, ok := request.MultipartForm.File[key]
	if !ok || len(files) == 0 {
		return nil
	}

	file, err := files[0].Open()
	if err != nil {
		return nil
	}

	fileData := make([]byte, files[0].Size)
	_, err = file.Read(fileData)
	if err != nil {
		return nil
	}

	return fileData
}

func GetMultipartZipFile(request *http.Request, key string) (*zip.Reader, error) {
	data := GetMultipartFormFile(request, key)
	if data == nil {
		return nil, nil
	}

	return zip.NewReader(bytes.NewReader(data), int64(len(data)))
}

// ReadMultipartZipFile reads the raw bytes of a multipart file field and
// returns a zip.Reader over them. Unlike GetMultipartFormFile it uses
// io.ReadAll so a short first Read cannot truncate a multi-megabyte package.
func ReadMultipartZipFile(request *http.Request, key string) ([]byte, *zip.Reader, error) {
	files, ok := request.MultipartForm.File[key]
	if !ok || len(files) == 0 {
		return nil, nil, nil
	}

	file, err := files[0].Open()
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()

	data, err := io.ReadAll(file)
	if err != nil {
		return nil, nil, err
	}

	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return data, nil, err
	}

	return data, reader, nil
}

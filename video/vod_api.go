package video

import (
	"bytes"
	"log/slog"
	"time"
)

type UploadAddress struct {
	Endpoint string `json:"Endpoint"`
	Bucket   string `json:"Bucket"`
	FileName string `json:"FileName"`
}

type UploadAuth struct {
	SecurityToken   string    `json:"SecurityToken"`
	AccessKeyId     string    `json:"AccessKeyId"`
	ExpireUTCTime   time.Time `json:"ExpireUTCTime"`
	AccessKeySecret string    `json:"AccessKeySecret"`
	Expiration      string    `json:"Expiration"`
	Region          string    `json:"Region"`
}

func GetVideoPlayAuth(videoId string) (string, error) {
	return "", errNoVodClient
}

func UploadVideo(fileId, filename string, fileBuffer *bytes.Buffer) (string, error) {
	return "", errNoVodClient
}

func GetVideoCoverUrl(videoId string) string {
	slog.Warn("vod: video info not read", "video", videoId, "err", errNoVodClient)
	return ""
}

func GetVideoFileUrl(videoId string) string {
	slog.Warn("vod: mezzanine info not read", "video", videoId, "err", errNoVodClient)
	return ""
}

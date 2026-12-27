package video

import "errors"

var VodClient any

var errNoVodClient = errors.New("video: legacy Aliyun VOD SDK removed")

func SetVodClient(region, clientId, clientSecret string) error {
	return errNoVodClient
}

package object

import "fmt"

type AlibabaCloudParser struct{}

func (p *AlibabaCloudParser) ScanAssets(owner string, provider *Provider) ([]*Asset, error) {
	return nil, fmt.Errorf("object: legacy Alibaba Cloud resource scanner SDK removed")
}

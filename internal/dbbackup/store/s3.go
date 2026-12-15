package store

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

func client(ctx context.Context) (*s3.Client, error) {
	cfg, err := config.LoadDefaultConfig(ctx, config.WithDefaultRegion("us-east-1"))
	if err != nil {
		return nil, err
	}
	return s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.UsePathStyle = os.Getenv("AWS_ENDPOINT_URL_S3") != "" || os.Getenv("AWS_ENDPOINT_URL") != ""
	}), nil
}

func (dst location) upload(ctx context.Context, data []byte) error {
	c, err := client(ctx)
	if err != nil {
		return err
	}
	_, err = c.PutObject(ctx, &s3.PutObjectInput{
		Bucket: &dst.bucket, Key: &dst.key, Body: bytes.NewReader(data), IfNoneMatch: aws.String("*"),
	})
	return err
}

func (src location) download(ctx context.Context) (io.ReadCloser, error) {
	c, err := client(ctx)
	if err != nil {
		return nil, err
	}
	obj, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: &src.bucket, Key: &src.key})
	if err != nil {
		return nil, err
	}
	return obj.Body, nil
}

func (dir location) listS3(ctx context.Context) ([]string, func(string) error, error) {
	c, err := client(ctx)
	if err != nil {
		return nil, nil, err
	}
	prefix := dir.key + "/"
	pages := s3.NewListObjectsV2Paginator(c, &s3.ListObjectsV2Input{
		Bucket: &dir.bucket, Prefix: &prefix, Delimiter: aws.String("/"),
	})
	var names []string
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, nil, err
		}
		for _, obj := range page.Contents {
			if name, ok := strings.CutPrefix(aws.ToString(obj.Key), prefix); ok && scheduled.MatchString(name) {
				names = append(names, name)
			}
		}
	}
	remove := func(name string) error {
		_, err := c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &dir.bucket, Key: aws.String(prefix + name)})
		return err
	}
	return names, remove, nil
}

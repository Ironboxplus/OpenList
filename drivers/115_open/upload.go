package _115_open

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	sdk "github.com/OpenListTeam/115-sdk-go"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	netutil "github.com/OpenListTeam/OpenList/v4/internal/net"
	streamPkg "github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"github.com/aliyun/aliyun-oss-go-sdk/oss"
	"github.com/avast/retry-go"
	log "github.com/sirupsen/logrus"
)

type UploadCallbackResult struct {
	State   bool   `json:"state"`
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    struct {
		PickCode string `json:"pick_code"`
		FileName string `json:"file_name"`
		FileSize int64  `json:"file_size"`
		FileID   string `json:"file_id"`
		Sha1     string `json:"sha1"`
		Cid      string `json:"cid"`
	} `json:"data"`
}

// checkUploadCallback reads 115's answer to an upload's OSS callback and returns
// the id of the file it made.
func checkUploadCallback(bodyBytes []byte) (string, error) {
	if len(bodyBytes) == 0 {
		return "", fmt.Errorf("115 upload callback returned empty response")
	}
	var result UploadCallbackResult
	if err := json.Unmarshal(bodyBytes, &result); err != nil {
		return "", fmt.Errorf("115 upload callback response parse error: %w (body: %s)", err, string(bodyBytes))
	}
	if !result.State {
		return "", fmt.Errorf("115 upload callback failed: code=%d, message=%s", result.Code, result.Message)
	}
	return result.Data.FileID, nil
}

// isTokenExpiredError 检测是否为OSS凭证过期错误
func isTokenExpiredError(err error) bool {
	if err == nil {
		return false
	}
	errStr := err.Error()
	return strings.Contains(errStr, "SecurityTokenExpired") ||
		strings.Contains(errStr, "InvalidAccessKeyId")
}

// isPartAlreadyExistError 检测是否为分片已存在错误（超时后重试时 OSS 返回 409）
func isPartAlreadyExistError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "PartAlreadyExist")
}

func calPartSize(fileSize int64) int64 {
	var partSize int64 = 20 * utils.MB
	if fileSize > partSize {
		if fileSize > 1*utils.TB { // file Size over 1TB
			partSize = 5 * utils.GB // file part size 5GB
		} else if fileSize > 768*utils.GB { // over 768GB
			partSize = 109951163 // ≈ 104.8576MB, split 1TB into 10,000 part
		} else if fileSize > 512*utils.GB { // over 512GB
			partSize = 82463373 // ≈ 78.6432MB
		} else if fileSize > 384*utils.GB { // over 384GB
			partSize = 54975582 // ≈ 52.4288MB
		} else if fileSize > 256*utils.GB { // over 256GB
			partSize = 41231687 // ≈ 39.3216MB
		} else if fileSize > 128*utils.GB { // over 128GB
			partSize = 27487791 // ≈ 26.2144MB
		}
	}
	return partSize
}

func (d *Open115) singleUpload(ctx context.Context, tempF model.File, tokenResp *sdk.UploadGetTokenResp, initResp *sdk.UploadInitResp) error {
	ossClient, err := netutil.NewOSSClient(tokenResp.Endpoint, tokenResp.AccessKeyId, tokenResp.AccessKeySecret, oss.SecurityToken(tokenResp.SecurityToken))
	if err != nil {
		return err
	}
	bucket, err := ossClient.Bucket(initResp.Bucket)
	if err != nil {
		return err
	}

	var bodyBytes []byte
	err = bucket.PutObject(initResp.Object, tempF,
		oss.Callback(base64.StdEncoding.EncodeToString([]byte(initResp.Callback.Value.Callback))),
		oss.CallbackVar(base64.StdEncoding.EncodeToString([]byte(initResp.Callback.Value.CallbackVar))),
		oss.CallbackResult(&bodyBytes),
	)
	if err != nil {
		return err
	}
	_, err = checkUploadCallback(bodyBytes)
	return err
}

// retryExpiredToken retries only the rejected OSS operation, preserving the upload ID.
func retryExpiredToken(refresh func() error, operation func() error) error {
	err := operation()
	var serviceErr oss.ServiceError
	if !errors.As(err, &serviceErr) || serviceErr.Code != "SecurityTokenExpired" {
		return err
	}
	if err := refresh(); err != nil {
		return err
	}
	return operation()
}

// multpartUpload uploads stream in parts and returns the id of the file 115 made.
func (d *Open115) multpartUpload(ctx context.Context, stream model.FileStreamer, up driver.UpdateProgress, tokenResp *sdk.UploadGetTokenResp, initResp *sdk.UploadInitResp) (string, error) {
	// 创建OSS客户端的辅助函数
	createBucket := func(token *sdk.UploadGetTokenResp) (*oss.Bucket, error) {
		ossClient, err := netutil.NewOSSClient(token.Endpoint, token.AccessKeyId, token.AccessKeySecret, oss.SecurityToken(token.SecurityToken))
		if err != nil {
			return nil, err
		}
		return ossClient.Bucket(initResp.Bucket)
	}

	bucket, err := createBucket(tokenResp)
	if err != nil {
		return "", err
	}

	// refresh swaps in a new OSS token through the shared token cache (rate-limited via waitAPI)
	refresh := func() error {
		newToken, err := d.refreshUploadToken(ctx, tokenResp)
		if err != nil {
			return err
		}
		newBucket, err := createBucket(newToken)
		if err != nil {
			return err
		}
		tokenResp, bucket = newToken, newBucket
		return nil
	}

	var imur oss.InitiateMultipartUploadResult
	err = retryExpiredToken(refresh, func() error {
		var err error
		imur, err = bucket.InitiateMultipartUpload(initResp.Object, oss.Sequential(), oss.WithContext(ctx))
		return err
	})
	if err != nil {
		return "", err
	}

	fileSize := stream.GetSize()
	chunkSize := calPartSize(fileSize)
	ss, err := streamPkg.NewStreamSectionReader(stream, int(chunkSize), &up)
	if err != nil {
		return "", err
	}

	partNum := (stream.GetSize() + chunkSize - 1) / chunkSize
	parts := make([]oss.UploadPart, partNum)
	offset := int64(0)
	for i := int64(1); i <= partNum; i++ {
		if utils.IsCanceled(ctx) {
			return "", ctx.Err()
		}

		partSize := chunkSize
		if i == partNum {
			partSize = fileSize - (i-1)*chunkSize
		}
		rd, err := ss.GetSectionReader(offset, partSize)
		if err != nil {
			return "", err
		}
		err = retry.Do(func() error {
			return retryExpiredToken(refresh, func() error {
				if _, err := rd.Seek(0, io.SeekStart); err != nil {
					return err
				}
				part, err := bucket.UploadPart(imur, driver.NewLimitedUploadStream(ctx, rd), partSize, int(i), oss.WithContext(ctx))
				if err != nil {
					if isPartAlreadyExistError(err) {
						log.Infof("115 OSS part %d already exists, retrieving from ListUploadedParts", i)
						found := false
						marker := 0
						for {
							opts := []oss.Option{oss.WithContext(ctx)}
							if marker > 0 {
								opts = append(opts, oss.PartNumberMarker(marker))
							}
							lpr, listErr := bucket.ListUploadedParts(imur, opts...)
							if listErr != nil {
								return fmt.Errorf("part %d already exists but ListUploadedParts failed: %w", i, listErr)
							}
							for _, p := range lpr.UploadedParts {
								if p.PartNumber == int(i) {
									parts[i-1] = oss.UploadPart{PartNumber: p.PartNumber, ETag: p.ETag}
									log.Infof("115 OSS part %d recovered: ETag=%s", i, p.ETag)
									found = true
									break
								}
							}
							if found || !lpr.IsTruncated {
								break
							}
							nextMarker, convErr := strconv.Atoi(lpr.NextPartNumberMarker)
							if convErr != nil || nextMarker <= marker {
								break
							}
							marker = nextMarker
						}
						if found {
							return nil
						}
						return fmt.Errorf("part %d reported as existing but not found in ListUploadedParts", i)
					}
					return err
				}
				parts[i-1] = part
				return nil
			})
		},
			retry.Context(ctx),
			retry.Attempts(3),
			retry.DelayType(retry.BackOffDelay),
			retry.Delay(time.Second),
			retry.OnRetry(func(n uint, err error) {
				if isTokenExpiredError(err) {
					log.Warnf("115 OSS token expired, refreshing token...")
					if newToken, refreshErr := d.refreshUploadToken(ctx, tokenResp); refreshErr == nil {
						tokenResp = newToken
						if newBucket, bucketErr := createBucket(tokenResp); bucketErr == nil {
							bucket = newBucket
							log.Infof("115 OSS token refreshed successfully")
						} else {
							log.Errorf("Failed to create new bucket with refreshed token: %v", bucketErr)
						}
					} else {
						log.Errorf("Failed to refresh 115 OSS token: %v", refreshErr)
					}
				}
			}))
		ss.FreeSectionReader(rd)
		if err != nil {
			return "", err
		}

		if i == partNum {
			offset = fileSize
		} else {
			offset += partSize
		}
		up(float64(offset) * 100 / float64(fileSize))
	}

	var bodyBytes []byte
	err = retryExpiredToken(refresh, func() error {
		_, err := bucket.CompleteMultipartUpload(
			imur,
			parts,
			oss.Callback(base64.StdEncoding.EncodeToString([]byte(initResp.Callback.Value.Callback))),
			oss.CallbackVar(base64.StdEncoding.EncodeToString([]byte(initResp.Callback.Value.CallbackVar))),
			oss.CallbackResult(&bodyBytes),
			oss.WithContext(ctx),
		)
		return err
	})
	if err != nil {
		return "", err
	}
	return checkUploadCallback(bodyBytes)
}

package webgateway

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
)

const webAssetDiskBudget = 48 << 20
const webAssetDiskMagic = "WQA2"
const webAssetHeaderLimit = 64 << 10

// SetWebCacheDirectory 由 Android 私有 cacheDir 提供；目录内只存 immutable 代码，不保存 HTML 与接口。
func SetWebCacheDirectory(directory string) error {
	if !filepath.IsAbs(directory) {
		return os.ErrInvalid
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		return err
	}
	sharedWebAssets.Lock()
	defer sharedWebAssets.Unlock()
	sharedWebAssets.directory = directory
	return nil
}

func webAssetDirectory(root string, identity [32]byte) string {
	if root == "" {
		return ""
	}
	return filepath.Join(root, hex.EncodeToString(identity[:]))
}

func assetFile(directory, key string) string {
	digest := sha256.Sum256([]byte(key))
	return filepath.Join(directory, hex.EncodeToString(digest[:])+".bin")
}

func clearWebAssetFiles(directory string) {
	if directory != "" {
		_ = os.RemoveAll(directory)
	}
}

func readWebAsset(directory, key string) (webAsset, bool) {
	if directory == "" {
		return webAsset{}, false
	}
	path := assetFile(directory, key)
	info, err := os.Stat(path)
	if err != nil || info.Size() <= 8 || info.Size() > int64(webAssetLimit+webAssetHeaderLimit+8) {
		return webAsset{}, false
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) <= 8 || string(data[:4]) != webAssetDiskMagic {
		return webAsset{}, false
	}
	headerLen := int(binary.BigEndian.Uint32(data[4:8]))
	if headerLen <= 0 || headerLen > webAssetHeaderLimit || 8+headerLen >= len(data) {
		return webAsset{}, false
	}
	var header http.Header
	if json.Unmarshal(data[8:8+headerLen], &header) != nil {
		return webAsset{}, false
	}
	body := data[8+headerLen:]
	if len(body) == 0 || len(body) > webAssetLimit {
		return webAsset{}, false
	}
	return webAsset{header: header, body: body}, true
}

func writeWebAsset(directory, key string, asset webAsset) bool {
	if os.MkdirAll(directory, 0700) != nil {
		return false
	}
	headerData, err := json.Marshal(asset.header)
	if err != nil || len(headerData) == 0 || len(headerData) > webAssetHeaderLimit || len(asset.body) == 0 || len(asset.body) > webAssetLimit {
		return false
	}
	var prefix [8]byte
	copy(prefix[:4], webAssetDiskMagic)
	binary.BigEndian.PutUint32(prefix[4:8], uint32(len(headerData)))
	file, err := os.CreateTemp(directory, ".writing-")
	if err != nil {
		return false
	}
	name := file.Name()
	defer os.Remove(name)
	if _, err = file.Write(prefix[:]); err == nil {
		_, err = file.Write(headerData)
	}
	if err == nil {
		_, err = file.Write(asset.body)
	}
	if err != nil {
		_ = file.Close()
		return false
	}
	return file.Close() == nil && os.Rename(name, assetFile(directory, key)) == nil
}

func pruneWebAssetFiles(directory string) {
	// 按所有电脑／授权分区一起控制磁盘用量，淘汰较旧的代码版本。
	root := filepath.Dir(directory)
	var files []struct {
		path string
		info os.FileInfo
	}
	var size int64
	_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		ext := filepath.Ext(path)
		if err == nil && !info.IsDir() && (ext == ".bin" || ext == ".json") {
			files = append(files, struct {
				path string
				info os.FileInfo
			}{path, info})
			size += info.Size()
		}
		return nil
	})
	if size <= webAssetDiskBudget {
		return
	}
	sort.Slice(files, func(i, j int) bool { return files[i].info.ModTime().Before(files[j].info.ModTime()) })
	for _, entry := range files {
		if size <= webAssetDiskBudget {
			break
		}
		if os.Remove(entry.path) == nil {
			size -= entry.info.Size()
		}
	}
}

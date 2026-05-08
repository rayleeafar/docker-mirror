package registry

import "time"

// Constants for the Docker Registry HTTP API V2.
const (
	HeaderDockerDistributionAPI      = "Docker-Distribution-API-Version"
	HeaderDockerDistributionAPIValue = "registry/2.0"
	HeaderContentDigest              = "Docker-Content-Digest"
	HeaderContentType                = "Content-Type"
	HeaderAuth                       = "Authorization"
	HeaderBearer                     = "Bearer"
	HeaderWwwAuthenticate            = "Www-Authenticate"
	HeaderLocation                   = "Location"
	HeaderRange                      = "Range"
	HeaderContentLength              = "Content-Length"
	HeaderContentRange               = "Content-Range"
	HeaderUploadUUID                 = "Docker-Upload-UUID"

	MediaTypeManifestV1        = "application/vnd.docker.distribution.manifest.v1+json"
	MediaTypeManifestV2        = "application/vnd.docker.distribution.manifest.v2+json"
	MediaTypeManifestList      = "application/vnd.docker.distribution.manifest.list.v2+json"
	MediaTypeManifestOCIv1     = "application/vnd.oci.image.manifest.v1+json"
	MediaTypeManifestOCIIndex  = "application/vnd.oci.image.index.v1+json"
	MediaTypeConfigJSON        = "application/vnd.docker.container.image.v1+json"
	MediaTypeOCIConfigJSON     = "application/vnd.oci.image.config.v1+json"
	MediaTypeLayerTarGzip      = "application/vnd.docker.image.rootfs.diff.tar.gzip"
	MediaTypeLayerOCI          = "application/vnd.oci.image.layer.v1.tar+gzip"
	MediaTypeLayerOCINonDist   = "application/vnd.oci.image.layer.nondistributable.v1.tar+gzip"
)

// ManifestMediaTypes lists all valid manifest content types.
var ManifestMediaTypes = []string{
	MediaTypeManifestV1,
	MediaTypeManifestV2,
	MediaTypeManifestList,
	MediaTypeManifestOCIv1,
	MediaTypeManifestOCIIndex,
}

// UpstreamResponse wraps the response from an upstream registry request.
type UpstreamResponse struct {
	StatusCode   int
	Body         []byte
	ContentType  string
	ContentDigest string
	ContentLength int64
}

// RepositoryList is the response from the _catalog endpoint.
type RepositoryList struct {
	Repositories []string `json:"repositories"`
}

// BlobUploadState tracks the state of an in-progress blob upload.
type BlobUploadState struct {
	UUID         string
	Repository   string
	Offset       int64
	StartedAt    time.Time
}

// IsManifestMediaType checks if the given content type is a manifest type.
func IsManifestMediaType(contentType string) bool {
	for _, mt := range ManifestMediaTypes {
		if mt == contentType {
			return true
		}
	}
	return false
}

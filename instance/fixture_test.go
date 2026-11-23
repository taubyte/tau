package instance

import (
	"github.com/taubyte/tau/pkg/specs"
)

// The smallest compiled project exercising the whole path, hand-written so the
// wiring is readable in one screen. Its workload is a service on an image, which
// somebody else built, so nothing has to build it for a node to resolve it.

const (
	projectID = "09b83a85-a957-8020-b4be-3f4bc085572b"
	secretID  = "55802f1c-7404-8477-9634-09040ec30f24"

	// codePackageID is the package every function here runs, and imagePackageID the
	// image every service does.
	codePackageID  = "f8a23034-a91f-8812-b697-51c8e2327bad"
	imagePackageID = "6e012f95-c051-8882-b456-e9d2e405fcd9"
)

func compiled() []byte {
	return []byte(`{
		"object": {
			"id": "` + projectID + `",
			"name": "shop",
			"package": {
				"` + imagePackageID + `": {"name": "image", "type": "oci",
					"source": {"kind": "image", "image": "ghcr.io/acme/checkout:1"}}
			},
			"service": {
				"6dfadd7a-8f79-882d-b5d2-099f33c4c7d8": {
					"name": "checkout",
					"package": {"name": "` + imagePackageID + `"},
					"ports": {"http": {"number": 8080}}
				}
			},
			"gateway": {
				"2b9fa01e-0ba2-8ba4-810a-df7fc5c1ae45": {
					"name": "shop",
					"routing": "routes",
					"routes": [{
						"path": "/", "match": "prefix",
						"handler": {"kind": "service", "name": "checkout", "port": "http"}
					}]
				}
			},
			"zone": {
				"ef9d2190-bc23-8f1f-b2bd-795167dbb307": {
					"name": "example_com",
					"fqdn": "example.com",
					"inject": [{"name": "shop", "to": {"kind": "gateway", "gateway": "shop"}}]
				}
			}
		},
		"indexes": {
			"projects/` + projectID + `/package/image/links": [
				"branches/main/projects/` + projectID + `/package/` + imagePackageID + `"],
			"projects/` + projectID + `/service/checkout/links": [
				"branches/main/projects/` + projectID + `/service/6dfadd7a-8f79-882d-b5d2-099f33c4c7d8"],
			"projects/` + projectID + `/gateway/shop/links": [
				"branches/main/projects/` + projectID + `/gateway/2b9fa01e-0ba2-8ba4-810a-df7fc5c1ae45"],
			"projects/` + projectID + `/zone/example_com/links": [
				"branches/main/projects/` + projectID + `/zone/ef9d2190-bc23-8f1f-b2bd-795167dbb307"],
			"generated/` + projectID + `/shop/links": [
				"branches/main/projects/` + projectID + `/gateway/2b9fa01e-0ba2-8ba4-810a-df7fc5c1ae45"],
			"hosts/` + projectID + `/com.example.shop/links": [
				"branches/main/projects/` + projectID + `/gateway/2b9fa01e-0ba2-8ba4-810a-df7fc5c1ae45",
				"branches/main/projects/` + projectID + `/zone/ef9d2190-bc23-8f1f-b2bd-795167dbb307"]
		}
	}`)
}

func workerTarget() specs.Address {
	return specs.Address{Project: "shop", Environment: "prod", Kind: "service", Name: "checkout"}
}

// builtByThePlatform is a project whose one function runs a package the platform
// builds, so the only seam it needs is the plm service's.
func builtByThePlatform() []byte {
	return []byte(`{
		"object": {
			"id": "` + projectID + `",
			"name": "shop",
			"package": {
				"` + codePackageID + `": {"name": "code", "type": "wasm"}
			},
			"function": {
				"6dfadd7a-8f79-882d-b5d2-099f33c4c7d8": {
					"name": "built",
					"execution": {"call": "handle", "memory": 33554432},
					"package": {"name": "` + codePackageID + `"}
				}
			}
		},
		"indexes": {
			"projects/` + projectID + `/package/code/links": [
				"branches/main/projects/` + projectID + `/package/` + codePackageID + `"],
			"projects/` + projectID + `/function/built/links": [
				"branches/main/projects/` + projectID + `/function/6dfadd7a-8f79-882d-b5d2-099f33c4c7d8"]
		}
	}`)
}

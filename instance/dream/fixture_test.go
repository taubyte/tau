//go:build dreaming

package dream_test

// The smallest compiled project that exercises the whole path: one function,
// one gateway, one name.
const projectID = "09b83a85-a957-8020-b4be-3f4bc085572b"

// zoneID is the project's own zone, `example.com`. It is a constant because
// more than one fixture in this package puts a name in it.
const zoneID = "ef9d2190-bc23-8f1f-b2bd-795167dbb307"

// checkoutID is the one function compiled() declares, and checkoutPackageID what it
// runs.
const (
	checkoutID        = "6dfadd7a-8f79-882d-b5d2-099f33c4c7d8"
	checkoutPackageID = "98df943a-a1dd-8f8c-b462-ee908b5868b9"
)

func compiled() []byte {
	return []byte(`{
		"object": {
			"id": "` + projectID + `",
			"name": "shop",
			"function": {
				"` + checkoutID + `": {
					"name": "checkout",
					"execution": {"call": "handle", "memory": 33554432},
					"package": {"name": "` + checkoutPackageID + `"}
				}
			},
			"package": {
				"` + checkoutPackageID + `": {"name": "checkout-code", "type": "wasm", "source": "services/checkout"}
			},
			"gateway": {
				"2b9fa01e-0ba2-8ba4-810a-df7fc5c1ae45": {
					"name": "shop",
					"routing": "routes",
					"routes": [{
						"path": "/", "match": "prefix",
						"handler": {"kind": "function", "name": "checkout"}
					}]
				}
			},
			"zone": {
				"` + zoneID + `": {
					"name": "example-com",
					"fqdn": "example.com",
					"inject": [{"name": "shop", "to": {"kind": "gateway", "gateway": "shop"}}]
				}
			}
		},
		"indexes": {
			"projects/` + projectID + `/package/checkout-code/links": [
				"branches/main/projects/` + projectID + `/package/` + checkoutPackageID + `"],
			"projects/` + projectID + `/function/checkout/links": [
				"branches/main/projects/` + projectID + `/function/` + checkoutID + `"],
			"projects/` + projectID + `/gateway/shop/links": [
				"branches/main/projects/` + projectID + `/gateway/2b9fa01e-0ba2-8ba4-810a-df7fc5c1ae45"],
			"projects/` + projectID + `/zone/example-com/links": [
				"branches/main/projects/` + projectID + `/zone/` + zoneID + `"],
			"generated/` + projectID + `/shop/links": [
				"branches/main/projects/` + projectID + `/gateway/2b9fa01e-0ba2-8ba4-810a-df7fc5c1ae45"],
			"hosts/` + projectID + `/com.example.shop/links": [
				"branches/main/projects/` + projectID + `/gateway/2b9fa01e-0ba2-8ba4-810a-df7fc5c1ae45",
				"branches/main/projects/` + projectID + `/zone/` + zoneID + `"]
		}
	}`)
}

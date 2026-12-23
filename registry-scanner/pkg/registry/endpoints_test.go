package registry

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/argoproj-labs/argocd-image-updater/registry-scanner/pkg/image"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInferRegistryEndpointFromPrefix(t *testing.T) {
	prefix := "example.com"
	expectedAPIURL := "https://" + prefix
	endpoint := inferRegistryEndpointFromPrefix(prefix)
	assert.NotNil(t, endpoint)
	assert.Equal(t, prefix, endpoint.RegistryName)
	assert.Equal(t, prefix, endpoint.RegistryPrefix)
	assert.Equal(t, expectedAPIURL, endpoint.RegistryAPI)
	assert.Equal(t, TagListSortUnsorted, endpoint.TagListSort)
	assert.Equal(t, 20, endpoint.limit)
	assert.False(t, endpoint.Insecure)
}

func TestNewRegistryEndpoint(t *testing.T) {
	prefix := "example.com"
	name := "exampleRegistry"
	apiUrl := "https://api.example.com"
	credentials := "user:pass"
	defaultNS := "default"
	insecure := true
	tagListSort := TagListSortLatestFirst
	limit := 10
	credsExpire := time.Minute * 30
	endpoint := NewRegistryEndpoint(prefix, name, apiUrl, credentials, defaultNS, insecure, tagListSort, limit, credsExpire)
	assert.NotNil(t, endpoint)
	assert.Equal(t, name, endpoint.RegistryName)
	assert.Equal(t, prefix, endpoint.RegistryPrefix)
	assert.Equal(t, strings.TrimSuffix(apiUrl, "/"), endpoint.RegistryAPI)
	assert.Equal(t, credentials, endpoint.Credentials)
	assert.Equal(t, credsExpire, endpoint.CredsExpire)
	assert.Equal(t, insecure, endpoint.Insecure)
	assert.Equal(t, defaultNS, endpoint.DefaultNS)
	assert.Equal(t, tagListSort, endpoint.TagListSort)
	assert.Equal(t, limit, endpoint.limit)
}

func TestTagListSortFromString(t *testing.T) {
	t.Run("returns TagListSortLatestFirst for 'latest-first'", func(t *testing.T) {
		result := TagListSortFromString("latest-first")
		assert.Equal(t, TagListSortLatestFirst, result)
	})

	t.Run("returns TagListSortLatestLast for 'latest-last'", func(t *testing.T) {
		result := TagListSortFromString("latest-last")
		assert.Equal(t, TagListSortLatestLast, result)
	})

	t.Run("returns TagListSortUnsorted for 'none'", func(t *testing.T) {
		result := TagListSortFromString("none")
		assert.Equal(t, TagListSortUnsorted, result)
	})

	t.Run("returns TagListSortUnsorted for an empty string", func(t *testing.T) {
		result := TagListSortFromString("")
		assert.Equal(t, TagListSortUnsorted, result)
	})

	t.Run("returns TagListSortUnknown for an unknown value", func(t *testing.T) {
		result := TagListSortFromString("unknown-value")
		assert.Equal(t, TagListSortUnknown, result)
	})
}

func TestIsTimeSorted(t *testing.T) {
	t.Run("returns true for TagListSortLatestFirst", func(t *testing.T) {
		assert.True(t, TagListSortLatestFirst.IsTimeSorted())
	})
	t.Run("returns true for TagListSortLatestLast", func(t *testing.T) {
		assert.True(t, TagListSortLatestLast.IsTimeSorted())
	})
	t.Run("returns false for TagListSortUnsorted", func(t *testing.T) {
		assert.False(t, TagListSortUnsorted.IsTimeSorted())
	})
	t.Run("returns false for TagListSortUnknown", func(t *testing.T) {
		assert.False(t, TagListSortUnknown.IsTimeSorted())
	})
}

func TestTagListSort_String(t *testing.T) {
	t.Run("returns 'latest-first' for TagListSortLatestFirst", func(t *testing.T) {
		assert.Equal(t, TagListSortLatestFirstString, TagListSortLatestFirst.String())
	})

	t.Run("returns 'latest-last' for TagListSortLatestLast", func(t *testing.T) {
		assert.Equal(t, TagListSortLatestLastString, TagListSortLatestLast.String())
	})

	t.Run("returns 'unsorted' for TagListSortUnsorted", func(t *testing.T) {
		assert.Equal(t, TagListSortUnsortedString, TagListSortUnsorted.String())
	})

	t.Run("returns 'unknown' for TagListSortUnknown", func(t *testing.T) {
		assert.Equal(t, TagListSortUnknownString, TagListSortUnknown.String())
	})

	t.Run("returns 'unknown' for an undefined TagListSort value", func(t *testing.T) {
		var undefined TagListSort = 99
		assert.Equal(t, TagListSortUnknownString, undefined.String())
	})
}

func Test_GetEndpoints(t *testing.T) {
	RestoreDefaultRegistryConfiguration(context.Background())

	t.Run("Get default endpoint", func(t *testing.T) {
		ep, err := GetRegistryEndpoint(context.Background(), &image.ContainerImage{RegistryURL: ""})
		require.NoError(t, err)
		require.NotNil(t, ep)
		assert.Equal(t, "docker.io", ep.RegistryPrefix)
	})

	t.Run("Get GCR endpoint", func(t *testing.T) {
		ep, err := GetRegistryEndpoint(context.Background(), &image.ContainerImage{RegistryURL: "gcr.io"})
		require.NoError(t, err)
		require.NotNil(t, ep)
		assert.Equal(t, ep.RegistryPrefix, "gcr.io")
	})

	t.Run("Infer endpoint", func(t *testing.T) {
		ep, err := GetRegistryEndpoint(context.Background(), &image.ContainerImage{RegistryURL: "foobar.com"})
		require.NoError(t, err)
		require.NotNil(t, ep)
		assert.Equal(t, "foobar.com", ep.RegistryPrefix)
		assert.Equal(t, "https://foobar.com", ep.RegistryAPI)
	})
}

func Test_GetEndpointByImagePrefix(t *testing.T) {
	RestoreDefaultRegistryConfiguration(context.Background())
	defer RestoreDefaultRegistryConfiguration(context.Background())

	require.NoError(t, AddRegistryEndpoint(context.Background(), NewRegistryEndpoint("registry.example.com/project1", "Project 1", "https://registry.example.com", "", "", false, TagListSortUnsorted, 5, 0)))
	require.NoError(t, AddRegistryEndpoint(context.Background(), NewRegistryEndpoint("nexus.example", "Nexus", "https://nexus.example", "", "", false, TagListSortUnsorted, 5, 0)))

	t.Run("Match on path segment boundary", func(t *testing.T) {
		ep, err := GetRegistryEndpoint(context.Background(), &image.ContainerImage{RegistryURL: "registry.example.com", ImageName: "project1/app"})
		require.NoError(t, err)
		require.NotNil(t, ep)
		assert.Equal(t, "Project 1", ep.RegistryName)
	})
	t.Run("Do not match partial path segment", func(t *testing.T) {
		ep, err := GetRegistryEndpoint(context.Background(), &image.ContainerImage{RegistryURL: "registry.example.com", ImageName: "project10/app"})
		require.NoError(t, err)
		require.NotNil(t, ep)
		assert.NotEqual(t, "Project 1", ep.RegistryName)
		assert.Equal(t, "registry.example.com", ep.RegistryPrefix)
	})
	t.Run("Inferred host endpoint does not shadow configured prefix", func(t *testing.T) {
		ep, err := GetRegistryEndpoint(context.Background(), &image.ContainerImage{RegistryURL: "registry.example.com", ImageName: "project1/app"})
		require.NoError(t, err)
		require.NotNil(t, ep)
		assert.Equal(t, "Project 1", ep.RegistryName)
	})
	t.Run("Do not match partial host name", func(t *testing.T) {
		ep, err := GetRegistryEndpoint(context.Background(), &image.ContainerImage{RegistryURL: "nexus.example.internal", ImageName: "app"})
		require.NoError(t, err)
		require.NotNil(t, ep)
		assert.Equal(t, "nexus.example.internal", ep.RegistryPrefix)
		assert.Equal(t, "https://nexus.example.internal", ep.RegistryAPI)
	})
}

func Test_AddEndpoint(t *testing.T) {
	RestoreDefaultRegistryConfiguration(context.Background())

	t.Run("Add new endpoint", func(t *testing.T) {
		err := AddRegistryEndpoint(context.Background(), NewRegistryEndpoint("example.com", "Example", "https://example.com", "", "", false, TagListSortUnsorted, 5, 0))
		require.NoError(t, err)
	})
	t.Run("Get example.com endpoint", func(t *testing.T) {
		ep, err := GetRegistryEndpoint(context.Background(), &image.ContainerImage{RegistryURL: "example.com"})
		require.NoError(t, err)
		require.NotNil(t, ep)
		assert.Equal(t, ep.RegistryPrefix, "example.com")
		assert.Equal(t, ep.RegistryName, "Example")
		assert.Equal(t, ep.RegistryAPI, "https://example.com")
		assert.Equal(t, ep.Insecure, false)
		assert.Equal(t, ep.DefaultNS, "")
		assert.Equal(t, ep.TagListSort, TagListSortUnsorted)
	})
	t.Run("Change existing endpoint", func(t *testing.T) {
		err := AddRegistryEndpoint(context.Background(), NewRegistryEndpoint("example.com", "Example", "https://example.com", "", "library", true, TagListSortLatestFirst, 5, 0))
		require.NoError(t, err)
		ep, err := GetRegistryEndpoint(context.Background(), &image.ContainerImage{RegistryURL: "example.com"})
		require.NoError(t, err)
		require.NotNil(t, ep)
		assert.Equal(t, ep.Insecure, true)
		assert.Equal(t, ep.DefaultNS, "library")
		assert.Equal(t, ep.TagListSort, TagListSortLatestFirst)
	})
}

func Test_SetEndpointCredentials(t *testing.T) {
	RestoreDefaultRegistryConfiguration(context.Background())

	t.Run("Set credentials on default registry", func(t *testing.T) {
		err := SetRegistryEndpointCredentials(context.Background(), "", "env:FOOBAR")
		require.NoError(t, err)
		ep, err := GetRegistryEndpoint(context.Background(), &image.ContainerImage{RegistryURL: ""})
		require.NoError(t, err)
		require.NotNil(t, ep)
		assert.Equal(t, ep.Credentials, "env:FOOBAR")
	})

	t.Run("Unset credentials on default registry", func(t *testing.T) {
		err := SetRegistryEndpointCredentials(context.Background(), "", "")
		require.NoError(t, err)
		ep, err := GetRegistryEndpoint(context.Background(), &image.ContainerImage{RegistryURL: ""})
		require.NoError(t, err)
		require.NotNil(t, ep)
		assert.Equal(t, ep.Credentials, "")
	})
}

func Test_SelectRegistryBasedOnMaxPrefixContains(t *testing.T) {
	RestoreDefaultRegistryConfiguration(context.Background())

	t.Run("Set credentials on default registry", func(t *testing.T) {
		ctx := context.Background()
		err := SetRegistryEndpointCredentials(ctx, "foo.bar/prefix1", "env:FOOBAR_1")
		require.NoError(t, err)
		err = SetRegistryEndpointCredentials(ctx, "foo.bar/prefix2", "env:FOOBAR_2")
		require.NoError(t, err)
		err = SetRegistryEndpointCredentials(ctx, "foo.bar/prefix1/sub-prefix", "env:FOOBAR_SUB_1")
		require.NoError(t, err)

		ep, err := GetRegistryEndpoint(ctx, &image.ContainerImage{RegistryURL: "foo.bar", ImageName: "prefix1/sub-prefix/image"})
		require.NoError(t, err)
		require.NotNil(t, ep)
		assert.Equal(t, ep.Credentials, "env:FOOBAR_SUB_1")
	})
}

func Test_EndpointConcurrentAccess(t *testing.T) {
	RestoreDefaultRegistryConfiguration(context.Background())
	const numRuns = 50
	// Make sure we're not deadlocking on read
	t.Run("Concurrent read access", func(t *testing.T) {
		var wg sync.WaitGroup
		wg.Add(numRuns)
		for range numRuns {
			go func() {
				ep, err := GetRegistryEndpoint(context.Background(), &image.ContainerImage{RegistryURL: "gcr.io"})
				require.NoError(t, err)
				require.NotNil(t, ep)
				wg.Done()
			}()
		}
		wg.Wait()
	})

	// Make sure we're not deadlocking on write
	t.Run("Concurrent write access", func(t *testing.T) {
		var wg sync.WaitGroup
		wg.Add(numRuns)
		for i := range numRuns {
			go func(i int) {
				creds := fmt.Sprintf("secret:foo/secret-%d", i)
				err := SetRegistryEndpointCredentials(context.Background(), "", creds)
				require.NoError(t, err)
				ep, err := GetRegistryEndpoint(context.Background(), &image.ContainerImage{RegistryURL: ""})
				require.NoError(t, err)
				require.NotNil(t, ep)
				wg.Done()
			}(i)
		}
		wg.Wait()
	})
}

func Test_SetDefault(t *testing.T) {
	RestoreDefaultRegistryConfiguration(context.Background())

	dep := GetDefaultRegistry(context.Background())
	require.NotNil(t, dep)
	assert.Equal(t, "docker.io", dep.RegistryPrefix)
	assert.True(t, dep.IsDefault)

	ep, err := GetRegistryEndpoint(context.Background(), &image.ContainerImage{RegistryURL: "ghcr.io"})
	require.NoError(t, err)
	require.NotNil(t, ep)
	require.False(t, ep.IsDefault)

	SetDefaultRegistry(context.Background(), ep)
	assert.True(t, ep.IsDefault)
	assert.False(t, dep.IsDefault)
	require.NotNil(t, GetDefaultRegistry(context.Background()))
	assert.Equal(t, ep.RegistryPrefix, GetDefaultRegistry(context.Background()).RegistryPrefix)
}

func Test_DeepCopy(t *testing.T) {
	t.Run("DeepCopy endpoint object", func(t *testing.T) {
		ep, err := GetRegistryEndpoint(context.Background(), &image.ContainerImage{RegistryURL: "docker.pkg.github.com"})
		require.NoError(t, err)
		require.NotNil(t, ep)
		newEp := ep.DeepCopy()
		assert.Equal(t, ep.RegistryAPI, newEp.RegistryAPI)
		assert.Equal(t, ep.RegistryName, newEp.RegistryName)
		assert.Equal(t, ep.RegistryPrefix, newEp.RegistryPrefix)
		assert.Equal(t, ep.Credentials, newEp.Credentials)
		assert.Equal(t, ep.TagListSort, newEp.TagListSort)
		assert.Equal(t, ep.Username, newEp.Username)
		assert.Equal(t, ep.Ping, newEp.Ping)
	})
}

func Test_GetTagListSortFromString(t *testing.T) {
	t.Run("Get latest-first sorting", func(t *testing.T) {
		tls := TagListSortFromString("latest-first")
		assert.Equal(t, TagListSortLatestFirst, tls)
	})
	t.Run("Get latest-last sorting", func(t *testing.T) {
		tls := TagListSortFromString("latest-last")
		assert.Equal(t, TagListSortLatestLast, tls)
	})
	t.Run("Get none sorting explicit", func(t *testing.T) {
		tls := TagListSortFromString("none")
		assert.Equal(t, TagListSortUnsorted, tls)
	})
	t.Run("Get none sorting implicit", func(t *testing.T) {
		tls := TagListSortFromString("")
		assert.Equal(t, TagListSortUnsorted, tls)
	})
	t.Run("Get unknown sorting from unknown string", func(t *testing.T) {
		tls := TagListSortFromString("unknown")
		assert.Equal(t, TagListSortUnknown, tls)
	})
}

func TestGetTransport(t *testing.T) {
	ClearTransportCache()
	defer ClearTransportCache()
	t.Run("returns transport with default TLS config when Insecure is false", func(t *testing.T) {
		endpoint := &RegistryEndpoint{
			RegistryAPI: "secure-registry",
			Insecure:    false,
		}
		transport := endpoint.GetTransport(context.Background())

		assert.NotNil(t, transport)
		assert.NotNil(t, transport.TLSClientConfig)
		assert.Nil(t, transport.TLSClientConfig.RootCAs)
		assert.False(t, transport.TLSClientConfig.InsecureSkipVerify)
	})

	t.Run("trusts certificates from a registry CA file", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writer.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
		caFile := filepath.Join(t.TempDir(), "registry-ca.pem")
		require.NoError(t, os.WriteFile(caFile, certificate, 0600))

		endpoint, err := newRegistryEndpointFromConfig(RegistryConfiguration{
			Name:   "private registry",
			Prefix: "private.example.com",
			ApiURL: server.URL,
			CAFile: caFile,
		})
		require.NoError(t, err)

		client := &http.Client{Transport: endpoint.GetTransport(context.Background())}
		response, err := client.Get(server.URL)
		require.NoError(t, err)
		defer response.Body.Close()
		assert.Equal(t, http.StatusOK, response.StatusCode)
	})

	t.Run("trusts certificates from inline registry CA data", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writer.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
		endpoint, err := newRegistryEndpointFromConfig(RegistryConfiguration{
			Name:   "private registry",
			Prefix: "private.example.com",
			ApiURL: server.URL,
			CAData: string(certificate),
		})
		require.NoError(t, err)

		client := &http.Client{Transport: endpoint.GetTransport(context.Background())}
		response, err := client.Get(server.URL)
		require.NoError(t, err)
		defer response.Body.Close()
		assert.Equal(t, http.StatusOK, response.StatusCode)
	})

	t.Run("uses custom certificates when the system pool is unavailable", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writer.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		originalSystemCertPool := systemCertPool
		systemCertPool = func() (*x509.CertPool, error) {
			return nil, errors.New("system certificate pool unavailable")
		}
		t.Cleanup(func() { systemCertPool = originalSystemCertPool })

		certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
		rootCAs, err := loadRootCAs("", string(certificate))
		require.NoError(t, err)

		client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    rootCAs,
		}}}
		response, err := client.Get(server.URL)
		require.NoError(t, err)
		defer response.Body.Close()
		assert.Equal(t, http.StatusOK, response.StatusCode)
	})

	t.Run("auto-discovers Argo CD registry certificates", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writer.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
		originalPath := argoCDTLSCertsPath
		argoCDTLSCertsPath = t.TempDir()
		t.Cleanup(func() { argoCDTLSCertsPath = originalPath })
		caFile := filepath.Join(argoCDTLSCertsPath, "127.0.0.1")
		require.NoError(t, os.WriteFile(caFile, certificate, 0600))

		endpoint, err := newRegistryEndpointFromConfig(RegistryConfiguration{
			Name:   "private registry",
			Prefix: "private.example.com",
			ApiURL: server.URL,
		})
		require.NoError(t, err)
		assert.Equal(t, caFile, endpoint.CAFile)

		client := &http.Client{Transport: endpoint.GetTransport(context.Background())}
		response, err := client.Get(server.URL)
		require.NoError(t, err)
		defer response.Body.Close()
		assert.Equal(t, http.StatusOK, response.StatusCode)
	})

	t.Run("rejects an invalid registry CA file", func(t *testing.T) {
		caFile := filepath.Join(t.TempDir(), "invalid-ca.pem")
		require.NoError(t, os.WriteFile(caFile, []byte("not a certificate"), 0600))

		_, err := newRegistryEndpointFromConfig(RegistryConfiguration{
			Name:   "private registry",
			Prefix: "private.example.com",
			ApiURL: "https://private.example.com",
			CAFile: caFile,
		})
		require.ErrorContains(t, err, "does not contain a valid PEM certificate")
	})

	t.Run("rejects invalid inline registry CA data", func(t *testing.T) {
		_, err := newRegistryEndpointFromConfig(RegistryConfiguration{
			Name:   "private registry",
			Prefix: "private.example.com",
			ApiURL: "https://private.example.com",
			CAData: "not a certificate",
		})
		require.ErrorContains(t, err, "ca_data does not contain a valid PEM certificate")
	})

	t.Run("skips CA processing when insecure is true", func(t *testing.T) {
		endpoint, err := newRegistryEndpointFromConfig(RegistryConfiguration{
			Name:     "insecure registry",
			Prefix:   "insecure.example.com",
			ApiURL:   "https://insecure.example.com",
			Insecure: true,
			CAFile:   filepath.Join(t.TempDir(), "missing.pem"),
			CAData:   "not a certificate",
		})
		require.NoError(t, err)
		assert.Nil(t, endpoint.rootCAs)
		assert.True(t, endpoint.GetTransport(context.Background()).TLSClientConfig.InsecureSkipVerify)
	})

	t.Run("returns transport with insecure TLS config when Insecure is true", func(t *testing.T) {
		endpoint := &RegistryEndpoint{
			RegistryAPI: "insecure-registry",
			Insecure:    true,
		}
		transport := endpoint.GetTransport(context.Background())

		assert.NotNil(t, transport)
		assert.NotNil(t, transport.TLSClientConfig)
		assert.True(t, transport.TLSClientConfig.InsecureSkipVerify)
	})
}

func Test_RestoreDefaultRegistryConfiguration(t *testing.T) {
	// Call the function to restore default configuration
	RestoreDefaultRegistryConfiguration(context.Background())

	// Retrieve the default registry endpoint
	defaultEp := GetDefaultRegistry(context.Background())

	// Validate that the default registry endpoint is not nil
	require.NotNil(t, defaultEp)

	// Validate that the default registry endpoint has expected properties
	assert.Equal(t, "docker.io", defaultEp.RegistryPrefix)
	assert.True(t, defaultEp.IsDefault)
}

func TestConfiguredEndpoints(t *testing.T) {
	// Test the function
	endpoints := ConfiguredEndpoints()
	// Validate the output
	expected := []string{"docker.io"}
	require.Len(t, endpoints, len(expected), "The number of endpoints should match the expected number")
	assert.ElementsMatch(t, expected, endpoints, "The endpoints should match the expected values")

}

func TestAddRegistryEndpointFromConfig(t *testing.T) {
	t.Run("successfully adds registry endpoint from config", func(t *testing.T) {
		config := RegistryConfiguration{
			Prefix:      "example.com",
			Name:        "exampleRegistry",
			ApiURL:      "https://api.example.com",
			Credentials: "user:pass",
			DefaultNS:   "default",
			Insecure:    true,
			TagSortMode: "latest-first",
			Limit:       10,
			CredsExpire: time.Minute * 30,
		}
		err := AddRegistryEndpointFromConfig(context.Background(), config)
		require.NoError(t, err)
	})
}

// Test for transport caching and retrieval
func TestTransportCache(t *testing.T) {
	// Clean up cache before and after test
	ClearTransportCache()
	defer ClearTransportCache()

	endpoint := &RegistryEndpoint{
		RegistryAPI: "https://example.com",
		Insecure:    false,
	}

	// 1. Test cache MISS and creation of a new transport
	transport1 := endpoint.GetTransport(context.Background())
	assert.NotNil(t, transport1, "Transport should not be nil on cache miss")

	// 2. Test cache HIT
	transport2 := endpoint.GetTransport(context.Background())
	assert.NotNil(t, transport2, "Transport should not be nil on cache hit")
	assert.Same(t, transport1, transport2, "Should retrieve the same transport instance from cache")

	// 3. Test cache clearing
	ClearTransportCache()
	transport3 := endpoint.GetTransport(context.Background())
	assert.NotSame(t, transport1, transport3, "Should create a new transport after cache is cleared")

	// 4. Endpoints that share an API URL but have different TLS settings must not share transports.
	endpointWithCustomCA := &RegistryEndpoint{
		RegistryAPI:    endpoint.RegistryAPI,
		RegistryPrefix: endpoint.RegistryPrefix,
		CAFile:         "/different/ca.pem",
	}
	transport4 := endpointWithCustomCA.GetTransport(context.Background())
	assert.NotSame(t, transport3, transport4, "Should not share transports across TLS settings")
}

// Test for transport validation logic
func TestIsTransportValid(t *testing.T) {
	t.Run("valid transport", func(t *testing.T) {
		transport := &http.Transport{
			MaxIdleConns:        10,
			MaxIdleConnsPerHost: 5,
		}
		assert.True(t, isTransportValid(transport), "Should be a valid transport")
	})

	t.Run("nil transport", func(t *testing.T) {
		assert.False(t, isTransportValid(nil), "Nil transport should be invalid")
	})

	t.Run("invalid connection settings", func(t *testing.T) {
		transport := &http.Transport{
			MaxIdleConns: -1,
		}
		assert.False(t, isTransportValid(transport), "Transport with invalid settings should be invalid")
	})
}

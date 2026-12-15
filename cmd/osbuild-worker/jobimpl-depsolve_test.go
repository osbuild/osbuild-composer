package main_test

import (
	"fmt"
	"net/url"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"

	"github.com/osbuild/image-builder/pkg/depsolvednf"
	worker "github.com/osbuild/osbuild-composer/cmd/osbuild-worker"
)

func makeMockEntry() (*logrus.Entry, *test.Hook) {
	logger, hook := test.NewNullLogger()
	return logger.WithField("test", "test"), hook
}

func TestWorkerClientErrorFromDnfJson(t *testing.T) {
	dnfJsonErr := depsolvednf.Error{
		Kind:   "DepsolveError",
		Reason: "something is terribly wrong",
	}
	entry, hook := makeMockEntry()
	clientErr := worker.WorkerClientErrorFrom(dnfJsonErr, entry)
	assert.Equal(t, `Code: 20, Reason: DNF error occurred: DepsolveError, Details: something is terribly wrong`, clientErr.String())

	wrappedErr := fmt.Errorf("Wrap the error: %w", dnfJsonErr)
	clientErr = worker.WorkerClientErrorFrom(wrappedErr, entry)
	assert.Equal(t, `Code: 20, Reason: DNF error occurred: DepsolveError, Details: something is terribly wrong`, clientErr.String())

	assert.Equal(t, 0, len(hook.AllEntries()))
}

func TestWorkerClientErrorFromDnfJsonOtherKind(t *testing.T) {
	dnfJsonErr := depsolvednf.Error{
		Kind:   "something-else",
		Reason: "something is terribly wrong",
	}
	entry, hook := makeMockEntry()
	clientErr := worker.WorkerClientErrorFrom(dnfJsonErr, entry)
	assert.Equal(t, `Code: 22, Reason: DNF error occurred: something-else, Details: something is terribly wrong`, clientErr.String())
	assert.Equal(t, 1, len(hook.AllEntries()))
	assert.Equal(t, "Unhandled dnf-json error in depsolve job: DNF error occurred: something-else: something is terribly wrong", hook.LastEntry().Message)
}

func TestWorkerClientErrorFromOtherError(t *testing.T) {
	otherErr := fmt.Errorf("some error")
	entry, hook := makeMockEntry()
	clientErr := worker.WorkerClientErrorFrom(otherErr, entry)
	assert.Equal(t, `Code: 23, Reason: rpmmd error in depsolve job, Details: some error`, clientErr.String())
	assert.Equal(t, 0, len(hook.AllEntries()))
}

func TestWorkerClientErrorFromNil(t *testing.T) {
	entry, hook := makeMockEntry()
	clientErr := worker.WorkerClientErrorFrom(nil, entry)
	assert.Equal(t, `Code: 23, Reason: rpmmd error in depsolve job, Details: <nil>`, clientErr.String())
	assert.Equal(t, 1, len(hook.AllEntries()))
	assert.Equal(t, "workerClientErrorFrom expected an error to be processed. Not nil", hook.LastEntry().Message)
}

func TestCompareBaseURL(t *testing.T) {
	type testCase struct {
		BaseURL  string
		MTLSConf *worker.RepositoryMTLSConfig
		BAConf   *worker.RepositoryBasicAuthConfig
		Result   bool
	}
	baseurl, err := url.Parse("https://base.url/great/prefix")
	assert.NoError(t, err)
	testCases := map[string]testCase{
		"good": {
			BaseURL: "https://base.url/great/prefix/repo1",
			MTLSConf: &worker.RepositoryMTLSConfig{
				BaseURL: baseurl,
			},
			BAConf: &worker.RepositoryBasicAuthConfig{
				BaseURL: baseurl,
			},
			Result: true,
		},
		"bad-prefix-mtls": {
			BaseURL: "https://base.url/bad/prefix/repo1",
			MTLSConf: &worker.RepositoryMTLSConfig{
				BaseURL: baseurl,
			},
			Result: false,
		},
		"bad-prefix-ba": {
			BaseURL: "https://base.url/bad/prefix/repo1",
			BAConf: &worker.RepositoryBasicAuthConfig{
				BaseURL: baseurl,
			},
			Result: false,
		},
		"bad-host": {
			BaseURL: "https://bad-base.url/great/prefix/repo1",
			BAConf: &worker.RepositoryBasicAuthConfig{
				BaseURL: baseurl,
			},
			Result: false,
		},
		"bad-scheme": {
			BaseURL: "http://base.url/great/prefix/repo1",
			BAConf: &worker.RepositoryBasicAuthConfig{
				BaseURL: baseurl,
			},
			Result: false,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			if tc.MTLSConf != nil {
				result, err := tc.MTLSConf.CompareBaseURL(tc.BaseURL)
				assert.NoError(t, err)
				assert.Equal(t, tc.Result, result)
			}
			if tc.BAConf != nil {
				result, err := tc.BAConf.CompareBaseURL(tc.BaseURL)
				assert.NoError(t, err)
				assert.Equal(t, tc.Result, result)
			}
		})
	}

}

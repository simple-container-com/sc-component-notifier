// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package storage

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

func TestS3HasObjectsListsOneKey(t *testing.T) {
	for _, tc := range []struct {
		name     string
		contents string
		want     bool
	}{
		{name: "present", contents: "<Contents><Key>tenant/pending/row.json</Key></Contents>", want: true},
		{name: "empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query()
				if r.Method != http.MethodGet || r.URL.Path != "/test-bucket" ||
					query.Get("list-type") != "2" || query.Get("prefix") != "tenant/pending/" ||
					query.Get("max-keys") != "1" {
					t.Errorf("unexpected list request: %s %s", r.Method, r.URL)
				}
				w.Header().Set("Content-Type", "application/xml")
				_, _ = io.WriteString(w, "<ListBucketResult>"+tc.contents+"</ListBucketResult>")
			}))
			defer server.Close()
			st := &S3Store{
				cfg: S3Config{Bucket: "test-bucket"},
				client: s3.New(s3.Options{
					Region:       "us-east-1",
					Credentials:  aws.AnonymousCredentials{},
					BaseEndpoint: aws.String(server.URL),
					UsePathStyle: true,
				}),
			}

			if found, err := st.HasObjects(t.Context(), "/tenant/pending/"); err != nil || found != tc.want {
				t.Fatalf("HasObjects = %v, %v, want %v, nil", found, err, tc.want)
			}
		})
	}
}

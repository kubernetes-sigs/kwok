/*
Copyright 2023 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package metrics

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	dto "github.com/prometheus/client_model/go"
)

func TestHistogramObserve(t *testing.T) {
	opts := HistogramOpts{
		Name:    "name",
		Help:    "help",
		Buckets: []float64{0.5, 1, 2.5, 5, 10},
	}

	data := map[float64]uint64{
		0.9:  0b_00_00_01,
		1.0:  0b_00_00_10,
		1.1:  0b_00_01_00,
		2.4:  0b_00_10_00,
		10.0: 0b_01_00_00,
		11.0: 0b_10_00_00,
	}

	his := NewHistogram(opts)
	for le, count := range data {
		his.Set(le, count)
	}

	var out dto.Metric
	if err := his.Write(&out); err != nil {
		t.Fatalf("Failed to write metric: %v", err)
	}

	sampleCount := uint64(0)
	sampleSum := float64(0)
	for le, count := range data {
		sampleCount += count
		sampleSum += le * float64(count)
	}

	want := &dto.Histogram{
		SampleCount: new(sampleCount),
		SampleSum:   new(sampleSum),
		Bucket: []*dto.Bucket{
			{
				CumulativeCount: new(uint64(0b_00_00_00)),
				UpperBound:      new(0.5),
			},
			{
				CumulativeCount: new(uint64(0b_00_00_11)),
				UpperBound:      new(1.0),
			},
			{
				CumulativeCount: new(uint64(0b_00_11_11)),
				UpperBound:      new(2.5),
			},
			{
				CumulativeCount: new(uint64(0b_00_11_11)),
				UpperBound:      new(5.0),
			},
			{
				CumulativeCount: new(uint64(0b_01_11_11)),
				UpperBound:      new(10.0),
			},
			{
				CumulativeCount: new(uint64(0b_11_11_11)),
				UpperBound:      new(inf),
			},
		},
	}

	if diff := cmp.Diff(out.Histogram, want, cmpopts.IgnoreUnexported(dto.Histogram{}, dto.Bucket{})); diff != "" {
		t.Errorf("Histogram mismatch (-want +got):\n%s", diff)
	}
}

func TestHistogramTrailingBuckets(t *testing.T) {
	tests := []struct {
		name    string
		buckets []float64
		set     map[float64]uint64
		want    []uint64
	}{
		{
			// The way metrics.go fills a histogram from a Metric resource:
			// one Set per configured bucket and nothing above the last one.
			name:    "every bucket set",
			buckets: []float64{0.5, 1, 5},
			set:     map[float64]uint64{0.5: 2, 1: 3, 5: 2},
			want:    []uint64{2, 5, 7, 7},
		},
		{
			name:    "last finite bucket not set",
			buckets: []float64{1, 2, 3},
			set:     map[float64]uint64{1: 2, 2: 3},
			want:    []uint64{2, 5, 5, 5},
		},
		{
			name:    "only the first bucket set",
			buckets: []float64{1, 2, 3},
			set:     map[float64]uint64{1: 4},
			want:    []uint64{4, 4, 4, 4},
		},
		{
			name:    "nothing set",
			buckets: []float64{1, 2, 3},
			want:    []uint64{0, 0, 0, 0},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := NewHistogram(HistogramOpts{
				Name:    "test_histogram",
				Help:    "test histogram",
				Buckets: tt.buckets,
			})
			for le, val := range tt.set {
				h.Set(le, val)
			}

			var out dto.Metric
			if err := h.Write(&out); err != nil {
				t.Fatal(err)
			}

			got := out.GetHistogram().GetBucket()
			var counts []uint64
			for _, bucket := range got {
				counts = append(counts, bucket.GetCumulativeCount())
			}
			if diff := cmp.Diff(tt.want, counts); diff != "" {
				t.Errorf("cumulative counts (-want +got):\n%s", diff)
			}

			last := got[len(got)-1]
			if last.GetUpperBound() != inf {
				t.Fatalf("last bucket upper bound = %v, want +Inf", last.GetUpperBound())
			}
			if last.GetCumulativeCount() != out.GetHistogram().GetSampleCount() {
				t.Errorf("+Inf bucket = %d, want sample count %d", last.GetCumulativeCount(), out.GetHistogram().GetSampleCount())
			}
		})
	}
}

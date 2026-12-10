package server

import (
	"context"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/whyrusleeping/ycc/internal/hostperf"
	v1 "github.com/whyrusleeping/ycc/proto/ycc/v1"
)

// SetHostPerformance attaches the persistent daemon's host sampler.
func (s *Server) SetHostPerformance(h *hostperf.History) { s.hostPerformance = h }

func (s *Server) GetHostPerformance(context.Context, *connect.Request[v1.GetHostPerformanceRequest]) (*connect.Response[v1.GetHostPerformanceResponse], error) {
	resp := &v1.GetHostPerformanceResponse{}
	if s.hostPerformance != nil {
		for _, sample := range s.hostPerformance.Samples() {
			resp.Samples = append(resp.Samples, &v1.HostPerformanceSample{
				Timestamp: timestamppb.New(sample.Time), CpuPercent: sample.CPUPercent, GpuPercent: sample.GPUPercent,
				MemoryUsedBytes: sample.MemoryUsedBytes, MemoryTotalBytes: sample.MemoryTotalBytes,
			})
		}
	}
	return connect.NewResponse(resp), nil
}

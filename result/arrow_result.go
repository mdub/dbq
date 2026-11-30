package result

import (
	"bytes"
	"context"
	"fmt"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/ipc"
	"github.com/databricks/databricks-sdk-go"
	"github.com/databricks/databricks-sdk-go/service/sql"
	"io"
	"iter"
	"net/http"
)

// NewArrowResult creates a QueryResult from a Databricks API response
// that uses ARROW_STREAM format with EXTERNAL_LINKS disposition.
// The debugf function, if non-nil, is called with debug messages.
func NewArrowResult(ctx context.Context, client *databricks.WorkspaceClient, response *sql.StatementResponse, debugf func(string, ...any)) QueryResult {
	return &arrowResult{
		ctx:      ctx,
		response: response,
		debugf:   debugf,
		fetchChunk: func(ctx context.Context, statementID string, chunkIndex int) (*sql.ResultData, error) {
			return client.StatementExecution.GetStatementResultChunkN(ctx, sql.GetStatementResultChunkNRequest{
				StatementId: statementID,
				ChunkIndex:  chunkIndex,
			})
		},
	}
}

// arrowResult implements QueryResult by fetching Arrow IPC data
// from external links provided by the Databricks API.
type arrowResult struct {
	ctx        context.Context
	response   *sql.StatementResponse
	debugf     func(string, ...any)
	fetchChunk func(ctx context.Context, statementID string, chunkIndex int) (*sql.ResultData, error)
}

func (r *arrowResult) StatementID() string {
	return r.response.StatementId
}

func (r *arrowResult) ColumnNames() []string {
	if r.response.Manifest == nil || r.response.Manifest.Schema == nil {
		return nil
	}
	cols := r.response.Manifest.Schema.Columns
	names := make([]string, len(cols))
	for i, c := range cols {
		names[i] = c.Name
	}
	return names
}

func (r *arrowResult) Chunks() iter.Seq2[arrow.RecordBatch, error] {
	return func(yield func(arrow.RecordBatch, error) bool) {
		if r.response.Result == nil {
			return
		}

		var rows int64
		countingYield := func(batch arrow.RecordBatch, err error) bool {
			if batch != nil {
				rows += batch.NumRows()
			}
			return yield(batch, err)
		}

		chunk := r.response.Result
		for {
			for _, link := range chunk.ExternalLinks {
				if !r.yieldRecordsFromLink(link, countingYield) {
					return
				}
			}
			next := nextChunkIndex(chunk)
			if next == 0 {
				break
			}
			r.debugf("fetching chunk %d", next)
			var err error
			chunk, err = r.fetchChunk(r.ctx, r.response.StatementId, next)
			if err != nil {
				yield(nil, fmt.Errorf("failed to fetch chunk %d: %w", next, err))
				return
			}
		}

		if m := r.response.Manifest; m != nil && rows != m.TotalRowCount {
			yield(nil, fmt.Errorf("received %d rows, but the result has %d", rows, m.TotalRowCount))
		}
	}
}

// nextChunkIndex returns the index of the chunk following the given result
// data, or 0 if there is none. With EXTERNAL_LINKS disposition, the API
// reports this on each link rather than on the result data itself.
func nextChunkIndex(chunk *sql.ResultData) int {
	if chunk.NextChunkIndex > 0 {
		return chunk.NextChunkIndex
	}
	if n := len(chunk.ExternalLinks); n > 0 {
		return chunk.ExternalLinks[n-1].NextChunkIndex
	}
	return 0
}

// yieldRecordsFromLink downloads Arrow IPC data from an external link
// and yields each record batch. Returns false if iteration should stop.
func (r *arrowResult) yieldRecordsFromLink(link sql.ExternalLink, yield func(arrow.RecordBatch, error) bool) bool {
	if link.ExternalLink == "" {
		return true
	}

	data, err := fetchExternalLink(r.ctx, link)
	if err != nil {
		return yield(nil, fmt.Errorf("fetching chunk %d: %w", link.ChunkIndex, err))
	}

	for batch, err := range readArrowStream(bytes.NewReader(data)) {
		if err != nil {
			return yield(nil, fmt.Errorf("reading Arrow data for chunk %d: %w", link.ChunkIndex, err))
		}
		if !yield(batch, nil) {
			return false
		}
	}
	return true
}

// readArrowStream reads an Arrow IPC stream and yields record batches.
func readArrowStream(r io.Reader) iter.Seq2[arrow.RecordBatch, error] {
	return func(yield func(arrow.RecordBatch, error) bool) {
		reader, err := ipc.NewReader(r)
		if err != nil {
			yield(nil, fmt.Errorf("reading Arrow stream: %w", err))
			return
		}
		defer reader.Release()

		for reader.Next() {
			if !yield(reader.RecordBatch(), nil) {
				return
			}
		}
		if err := reader.Err(); err != nil {
			yield(nil, err)
		}
	}
}

// fetchExternalLink downloads data from a Databricks external link,
// including any required HTTP headers.
func fetchExternalLink(ctx context.Context, link sql.ExternalLink) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", link.ExternalLink, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range link.HttpHeaders {
		req.Header.Set(k, v)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d fetching external link", resp.StatusCode)
	}

	return io.ReadAll(resp.Body)
}

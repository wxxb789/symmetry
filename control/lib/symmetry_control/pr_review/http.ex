defmodule SymmetryControl.PrReview.Http do
  @moduledoc """
  Bounded streaming HTTP helper for Mode 3 PR review evidence fetches and
  tool-free reviewer API calls.

  Enforces exact response byte caps during streaming (BEFORE buffering the full
  response into memory) via Req's `into:` collector callback.
  """

  alias SymmetryControl.Contracts.RawJson

  @type request_opts :: [
          method: :get | :post,
          url: String.t(),
          headers: [{String.t(), String.t()}],
          body: iodata() | nil,
          max_bytes: pos_integer(),
          receive_timeout: pos_integer()
        ]

  @doc "Performs one HTTP request while enforcing `max_bytes` incrementally during streaming."
  @spec request(request_opts()) ::
          {:ok, binary()}
          | {:error, :response_too_large | {:http_status, non_neg_integer()} | {:transport, term()}}
  def request(opts) do
    case request_with_headers(opts) do
      {:ok, body, _headers} -> {:ok, body}
      {:error, reason} -> {:error, reason}
    end
  end

  @doc "Performs one HTTP request returning `{:ok, body, headers}` while enforcing `max_bytes` during streaming."
  @spec request_with_headers(request_opts()) ::
          {:ok, binary(), map()}
          | {:error, :response_too_large | {:http_status, non_neg_integer()} | {:transport, term()}}
  def request_with_headers(opts) do
    max_bytes = Keyword.fetch!(opts, :max_bytes)

    collector = fn {:data, chunk}, {req, resp} ->
      acc = Req.Response.get_private(resp, :bounded_acc, [])
      used = Req.Response.get_private(resp, :bounded_used, 0)
      next_used = used + byte_size(chunk)

      if next_used > max_bytes do
        resp = Req.Response.put_private(resp, :bounded_overflow, true)
        {:halt, {req, resp}}
      else
        resp =
          resp
          |> Req.Response.put_private(:bounded_acc, [chunk | acc])
          |> Req.Response.put_private(:bounded_used, next_used)

        {:cont, {req, resp}}
      end
    end

    req_opts =
      then(
        [
          method: Keyword.fetch!(opts, :method),
          url: Keyword.fetch!(opts, :url),
          headers: Keyword.get(opts, :headers, []),
          decode_body: false,
          retry: false,
          redirect: false,
          receive_timeout: Keyword.get(opts, :receive_timeout, 30_000),
          into: collector
        ],
        fn list ->
          case Keyword.get(opts, :body) do
            nil -> list
            body -> Keyword.put(list, :body, body)
          end
        end
      )

    case Req.request(req_opts) do
      {:ok, %Req.Response{} = resp} ->
        cond do
          Req.Response.get_private(resp, :bounded_overflow, false) ->
            {:error, :response_too_large}

          resp.status == 200 ->
            body =
              resp
              |> Req.Response.get_private(:bounded_acc, [])
              |> Enum.reverse()
              |> IO.iodata_to_binary()

            {:ok, body, resp.headers || %{}}

          true ->
            {:error, {:http_status, resp.status}}
        end

      {:error, reason} ->
        {:error, {:transport, reason}}
    end
  end

  @doc "Strict JSON decoder: runs `RawJson.scan/1` BEFORE `Jason.decode/1`."
  @spec strict_json_decode(binary()) :: {:ok, term()} | {:error, :invalid_json}
  def strict_json_decode(body) when is_binary(body) do
    with :ok <- RawJson.scan(body),
         {:ok, decoded} <- Jason.decode(body) do
      {:ok, decoded}
    else
      _other -> {:error, :invalid_json}
    end
  end
end

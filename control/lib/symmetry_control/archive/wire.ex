defmodule SymmetryControl.Archive.Wire do
  @moduledoc """
  Bounded body handling for archive ingest.

  Compressed bytes are capped before any decompression allocation, gzip is
  inflated in bounded input slices with a hard decompressed ceiling, and the
  resulting UTF-8 JSON is validated against the binding v2 schema before any
  row is touched. Errors carry the exact HTTP status and machine code the
  controller returns.
  """

  alias SymmetryControl.Contracts
  alias SymmetryControlWeb.Protocol

  @compressed_limit 512 * 1024
  @decompressed_limit 2 * 1024 * 1024
  @max_turns 100
  @max_content_bytes 32 * 1024
  @max_structured_payload_bytes 16 * 1024
  @inflate_input 4096

  @type failure :: %{status: atom(), code: String.t(), detail: String.t()}

  @spec decode_ingest(binary(), String.t() | nil, Path.t() | nil) ::
          {:ok, map()} | {:error, failure()}
  def decode_ingest(raw, content_encoding, contracts_dir \\ nil) when is_binary(raw) do
    with {:ok, decompressed} <- decompress(raw, content_encoding),
         {:ok, body} <- decode_schema(:archive_ingest_request, decompressed, contracts_dir),
         :ok <- validate_turns(body) do
      {:ok, body}
    end
  end

  @spec decompress(binary(), String.t() | nil) :: {:ok, binary()} | {:error, failure()}
  def decompress(raw, content_encoding) when is_binary(raw) do
    if byte_size(raw) > @compressed_limit do
      {:error, failure(:request_entity_too_large, "compressed_body_too_large", "request body exceeds 512 KiB")}
    else
      case normalize_encoding(content_encoding) do
        :gzip -> gunzip_bounded(raw)
        :identity -> allow_identity(raw)
        :other -> {:error, failure(:unsupported_media_type, "unsupported_content_encoding", "only gzip is supported")}
      end
    end
  end

  defp normalize_encoding(nil), do: :identity

  defp normalize_encoding(value) when is_binary(value) do
    case value |> String.downcase() |> String.trim() do
      "" -> :identity
      "identity" -> :identity
      "gzip" -> :gzip
      "x-gzip" -> :gzip
      _other -> :other
    end
  end

  defp allow_identity(raw) do
    if byte_size(raw) <= @decompressed_limit, do: {:ok, raw}, else: oversize()
  end

  defp gunzip_bounded(raw) do
    z = :zlib.open()

    try do
      :ok = :zlib.inflateInit(z, 31)

      case inflate(z, raw, [], 0) do
        {:ok, binary} ->
          :ok = :zlib.inflateEnd(z)
          {:ok, binary}

        {:error, _} = error ->
          error
      end
    rescue
      _error -> {:error, failure(:bad_request, "invalid_gzip", "request body is not valid gzip")}
    after
      :zlib.close(z)
    end
  end

  defp inflate(z, <<>>, acc, size) do
    case :zlib.safeInflate(z, <<>>) do
      {:continue, output} ->
        case collect(output, acc, size) do
          {:ok, acc, size} -> inflate(z, <<>>, acc, size)
          {:error, _} = error -> error
        end

      {:finished, output} ->
        finalize(output, acc, size)
    end
  end

  defp inflate(z, input, acc, size) do
    take = min(byte_size(input), @inflate_input)
    chunk = binary_part(input, 0, take)
    rest = binary_part(input, take, byte_size(input) - take)

    case :zlib.safeInflate(z, chunk) do
      {:continue, output} ->
        case collect(output, acc, size) do
          {:ok, acc, size} -> drain_and_continue(z, rest, acc, size)
          {:error, _} = error -> error
        end

      {:finished, output} ->
        case collect(output, acc, size) do
          {:ok, acc, size} ->
            if rest == <<>> do
              {:ok, IO.iodata_to_binary(Enum.reverse(acc))}
            else
              inflate(z, rest, acc, size)
            end

          {:error, _} = error ->
            error
        end
    end
  end

  defp drain_and_continue(z, rest, acc, size) do
    case :zlib.safeInflate(z, <<>>) do
      {:continue, output} ->
        case collect(output, acc, size) do
          {:ok, acc, size} -> drain_and_continue(z, rest, acc, size)
          {:error, _} = error -> error
        end

      {:finished, output} ->
        case collect(output, acc, size) do
          {:ok, acc, size} ->
            if rest == <<>> do
              {:ok, IO.iodata_to_binary(Enum.reverse(acc))}
            else
              inflate(z, rest, acc, size)
            end

          {:error, _} = error ->
            error
        end
    end
  end

  defp finalize(output, acc, size) do
    case collect(output, acc, size) do
      {:ok, acc, _size} -> {:ok, IO.iodata_to_binary(Enum.reverse(acc))}
      {:error, _} = error -> error
    end
  end

  defp collect(output, acc, size) do
    chunk = IO.iodata_to_binary(output)
    total = size + byte_size(chunk)

    if total > @decompressed_limit do
      oversize()
    else
      {:ok, [chunk | acc], total}
    end
  end

  defp oversize do
    {:error, failure(:request_entity_too_large, "decompressed_body_too_large", "decompressed body exceeds 2 MiB")}
  end

  defp decode_schema(schema, body, contracts_dir) do
    case Contracts.decode(schema, body, contracts_dir, max_bytes: @decompressed_limit) do
      {:ok, decoded} ->
        {:ok, decoded}

      {:error, code, message} ->
        {:error, failure(:unprocessable_entity, code |> Protocol.malformed_code() |> Atom.to_string(), message)}
    end
  end

  defp validate_turns(%{"sessions" => sessions}) do
    turns = Enum.flat_map(sessions, fn session -> session["turns"] || [] end)

    if length(turns) > @max_turns do
      {:error, failure(:unprocessable_entity, "too_many_turns", "batch exceeds 100 turns")}
    else
      Enum.reduce_while(turns, :ok, fn turn, :ok ->
        case validate_turn(turn) do
          :ok -> {:cont, :ok}
          {:error, _} = error -> {:halt, error}
        end
      end)
    end
  end

  defp validate_turns(_body), do: {:error, failure(:unprocessable_entity, "invalid_request", "sessions are required")}

  defp validate_turn(turn) do
    content = turn["content_text"] || ""
    declared = turn["content_sha256"] || ""
    computed = :sha256 |> :crypto.hash(content) |> Base.encode16(case: :lower)
    payload_bytes = structured_payload_bytes(turn["structured_payload"])

    cond do
      byte_size(content) > @max_content_bytes ->
        {:error, failure(:unprocessable_entity, "content_too_large", "turn content exceeds 32 KiB")}

      payload_bytes > @max_structured_payload_bytes ->
        {:error, failure(:unprocessable_entity, "structured_payload_too_large", "structured_payload exceeds 16 KiB")}

      declared != computed ->
        {:error, failure(:unprocessable_entity, "content_sha256_mismatch", "content_sha256 does not match content_text")}

      true ->
        :ok
    end
  end

  # PostgreSQL `jsonb::text` inserts a single space after `:` and `,` separators
  # (unlike compact Jason). Account for those bytes conservatively so a wire-valid
  # payload never violates `collected_turns_payload_check`.
  defp structured_payload_bytes(nil), do: 0
  defp structured_payload_bytes(payload) when is_map(payload), do: pg_jsonb_text_bytes(payload)
  defp structured_payload_bytes(_), do: @max_structured_payload_bytes + 1

  defp pg_jsonb_text_bytes(map) when is_map(map) do
    count = map_size(map)

    if count == 0 do
      2
    else
      inner =
        Enum.reduce(map, 0, fn {k, v}, acc ->
          acc + byte_size(Jason.encode!(to_string(k))) + 2 + pg_jsonb_text_bytes(v)
        end)

      2 + inner + (count - 1) * 2
    end
  end

  defp pg_jsonb_text_bytes(list) when is_list(list) do
    count = length(list)

    if count == 0 do
      2
    else
      inner = Enum.reduce(list, 0, fn elem, acc -> acc + pg_jsonb_text_bytes(elem) end)
      2 + inner + (count - 1) * 2
    end
  end

  # PostgreSQL 18 `jsonb::text` stores the exact decimal literal emitted by
  # Jason (`:erlang.float_to_binary(value, [:short])`) into PG `numeric` and
  # renders it via `numeric_out` (expanding scientific notation to plain decimal
  # digits while preserving fractional scale and normalizing `-0.0` to `0.0`).
  # Compute the exact `numeric_out` byte length without `max(compact, expanded)`
  # so values like `1e3` (`1.0e3` -> PG `1000` = 4B) and `1e-3` (`0.001` = 5B)
  # match Go (`caps.go`) and live PG 18.6 byte-for-byte.
  defp pg_jsonb_text_bytes(value) when is_float(value), do: pg_float_decimal_bytes(value)

  defp pg_jsonb_text_bytes(scalar), do: scalar |> Jason.encode!() |> byte_size()

  defp pg_float_decimal_bytes(value) when is_float(value) do
    formatted = :erlang.float_to_binary(value, [:short])

    case String.split(formatted, ["e", "E"]) do
      [mantissa, exp_str] ->
        {exp, ""} = Integer.parse(exp_str)

        {sign_bytes, unsigned} =
          if String.starts_with?(mantissa, "-"), do: {1, String.slice(mantissa, 1..-1//1)}, else: {0, mantissa}

        {int_part, frac_part} =
          case String.split(unsigned, ".") do
            [i, f] -> {i, f}
            [i] -> {i, ""}
          end

        # PostgreSQL 18 `jsonb::text` preserves fractional trailing zeroes from
        # Jason's float encoding (e.g. `1.0e-20` -> `0.000000000000000000010` =
        # 23 bytes, NOT 22). Compute exact fractional scale `max(len(frac) - exp, 0)`
        # without stripping trailing fractional zeroes.
        frac_scale = max(byte_size(frac_part) - exp, 0)
        combined = int_part <> frac_part
        all_digits = String.trim_leading(combined, "0")

        if all_digits == "" do
          # PostgreSQL numeric_out normalizes -0.0 to 0.0 (never emits a minus sign for zero).
          if frac_scale > 0, do: 2 + frac_scale, else: 1
        else
          leading_zeros = byte_size(combined) - byte_size(all_digits)
          decimal_pos = byte_size(int_part) + exp - leading_zeros

          cond do
            decimal_pos <= 0 ->
              sign_bytes + 2 + frac_scale

            frac_scale == 0 ->
              sign_bytes + decimal_pos

            true ->
              sign_bytes + decimal_pos + 1 + frac_scale
          end
        end

      [plain] ->
        if value == 0.0 and String.starts_with?(plain, "-"),
          do: byte_size(plain) - 1,
          else: byte_size(plain)
    end
  end

  defp failure(status, code, detail), do: %{status: status, code: code, detail: detail}
end

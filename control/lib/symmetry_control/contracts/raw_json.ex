defmodule SymmetryControl.Contracts.RawJson do
  @moduledoc """
  Strict raw-JSON wire scanner applied before schema validation.

  Rejects invalid UTF-8, duplicate object members at any depth, bare integers
  outside the IEEE-754 safe range, exponents outside the finite double range,
  documents above the shared byte cap, and trailing bytes. Schema validation
  alone cannot see these defects because most JSON decoders silently keep the
  last duplicate or lose integer precision.
  """

  @max_bytes 1_048_576
  @max_depth 256
  @max_safe_digits "9007199254740991"
  @number_regex ~r/^-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?$/
  @integer_regex ~r/^-?[0-9]+$/
  @simple_escapes %{
    ?" => "\"",
    ?\\ => "\\",
    ?/ => "/",
    ?b => "\b",
    ?f => "\f",
    ?n => "\n",
    ?r => "\r",
    ?t => "\t"
  }

  @type error_code ::
          :invalid_utf8 | :invalid_json | :duplicate_key | :unsafe_integer | :trailing_data | :payload_too_large

  @spec scan(binary(), pos_integer()) :: :ok | {:error, {error_code(), String.t()}}
  def scan(binary, max_bytes \\ @max_bytes) when is_binary(binary) and is_integer(max_bytes) and max_bytes > 0 do
    cond do
      byte_size(binary) > max_bytes ->
        {:error, {:payload_too_large, "payload exceeds the #{max_bytes}-byte wire cap"}}

      not String.valid?(binary) ->
        {:error, {:invalid_utf8, "payload is not valid UTF-8"}}

      true ->
        scan_valid_utf8(binary)
    end
  end

  defp scan_valid_utf8(binary) do
    index = parse_value(binary, skip_whitespace(binary, 0), 0)
    index = skip_whitespace(binary, index)

    if index == byte_size(binary) do
      :ok
    else
      fail(:trailing_data, "JSON document has trailing data")
    end
  catch
    {:wire, code, message} -> {:error, {code, message}}
  end

  defp fail(code, message), do: throw({:wire, code, message})

  defp peek(binary, index) when index >= byte_size(binary), do: :eof
  defp peek(binary, index), do: :binary.at(binary, index)

  defp skip_whitespace(binary, index) do
    case peek(binary, index) do
      byte when byte in [0x20, 0x09, 0x0A, 0x0D] -> skip_whitespace(binary, index + 1)
      _other -> index
    end
  end

  defp parse_value(_binary, _index, depth) when depth > @max_depth do
    fail(:invalid_json, "JSON nesting exceeds the supported depth")
  end

  defp parse_value(binary, index, depth), do: dispatch_value(peek(binary, index), binary, index, depth)

  defp dispatch_value(?{, binary, index, depth), do: parse_object(binary, index + 1, depth)
  defp dispatch_value(?[, binary, index, depth), do: parse_array(binary, index + 1, depth)
  defp dispatch_value(?", binary, index, _depth), do: elem(parse_string(binary, index), 1)
  defp dispatch_value(?t, binary, index, _depth), do: parse_literal(binary, index, "true")
  defp dispatch_value(?f, binary, index, _depth), do: parse_literal(binary, index, "false")
  defp dispatch_value(?n, binary, index, _depth), do: parse_literal(binary, index, "null")
  defp dispatch_value(?-, binary, index, _depth), do: parse_number(binary, index)
  defp dispatch_value(byte, binary, index, _depth) when byte in ?0..?9, do: parse_number(binary, index)
  defp dispatch_value(:eof, _binary, _index, _depth), do: fail(:invalid_json, "unexpected end of JSON document")
  defp dispatch_value(_other, _binary, _index, _depth), do: fail(:invalid_json, "invalid JSON value")

  defp parse_literal(binary, index, literal) do
    size = byte_size(literal)

    if index + size <= byte_size(binary) and binary_part(binary, index, size) == literal do
      index + size
    else
      fail(:invalid_json, "invalid JSON literal")
    end
  end

  defp parse_object(binary, index, depth) do
    index = skip_whitespace(binary, index)

    if peek(binary, index) == ?} do
      index + 1
    else
      parse_object_members(binary, index, depth + 1, MapSet.new())
    end
  end

  defp parse_object_members(binary, index, depth, seen) do
    index = skip_whitespace(binary, index)

    if peek(binary, index) != ?" do
      fail(:invalid_json, "object member name must be a string")
    end

    {name, index} = parse_string(binary, index)

    if MapSet.member?(seen, name) do
      fail(:duplicate_key, "duplicate JSON object member #{inspect(name)}")
    end

    index = skip_whitespace(binary, index)

    if peek(binary, index) != ?: do
      fail(:invalid_json, "expected ':' after object member name")
    end

    index = parse_value(binary, skip_whitespace(binary, index + 1), depth)
    index = skip_whitespace(binary, index)

    case peek(binary, index) do
      ?, -> parse_object_members(binary, index + 1, depth, MapSet.put(seen, name))
      ?} -> index + 1
      _other -> fail(:invalid_json, "expected ',' or '}' in object")
    end
  end

  defp parse_array(binary, index, depth) do
    index = skip_whitespace(binary, index)

    if peek(binary, index) == ?] do
      index + 1
    else
      parse_array_members(binary, index, depth + 1)
    end
  end

  defp parse_array_members(binary, index, depth) do
    index = parse_value(binary, index, depth)
    index = skip_whitespace(binary, index)

    case peek(binary, index) do
      ?, -> parse_array_members(binary, skip_whitespace(binary, index + 1), depth)
      ?] -> index + 1
      _other -> fail(:invalid_json, "expected ',' or ']' in array")
    end
  end

  defp parse_string(binary, quote_index) do
    parse_string(binary, quote_index + 1, quote_index + 1, [])
  end

  defp parse_string(binary, index, chunk_start, chunks) do
    case peek(binary, index) do
      :eof ->
        fail(:invalid_json, "unterminated JSON string")

      ?" ->
        chunk = binary_part(binary, chunk_start, index - chunk_start)
        {IO.iodata_to_binary(Enum.reverse([chunk | chunks])), index + 1}

      ?\\ ->
        chunk = binary_part(binary, chunk_start, index - chunk_start)
        {escaped, next} = parse_escape(binary, index + 1)
        parse_string(binary, next, next, [escaped, chunk | chunks])

      byte when byte < 0x20 ->
        fail(:invalid_json, "unescaped control character in JSON string")

      _other ->
        parse_string(binary, index + 1, chunk_start, chunks)
    end
  end

  defp parse_escape(binary, index) do
    case peek(binary, index) do
      ?u -> parse_unicode_escape(binary, index + 1)
      :eof -> fail(:invalid_json, "unterminated JSON escape")
      byte -> simple_escape(byte, index)
    end
  end

  defp simple_escape(byte, index) do
    case Map.fetch(@simple_escapes, byte) do
      {:ok, char} -> {char, index + 1}
      :error -> fail(:invalid_json, "invalid JSON escape")
    end
  end

  defp parse_unicode_escape(binary, index) do
    {unit, next} = read_hex_unit(binary, index)

    cond do
      unit in 0xD800..0xDBFF -> parse_surrogate_pair(binary, unit, next)
      unit in 0xDC00..0xDFFF -> fail(:invalid_utf8, "lone UTF-16 low surrogate escape")
      true -> {<<unit::utf8>>, next}
    end
  end

  defp parse_surrogate_pair(binary, high, index) do
    if peek(binary, index) != ?\\ or peek(binary, index + 1) != ?u do
      fail(:invalid_utf8, "lone UTF-16 high surrogate escape")
    end

    {low, after_low} = read_hex_unit(binary, index + 2)

    if low not in 0xDC00..0xDFFF do
      fail(:invalid_utf8, "invalid UTF-16 surrogate pair escape")
    end

    codepoint = 0x10000 + (high - 0xD800) * 0x400 + (low - 0xDC00)
    {<<codepoint::utf8>>, after_low}
  end

  defp read_hex_unit(binary, index) do
    if index + 4 > byte_size(binary) do
      fail(:invalid_json, "truncated \\u escape")
    end

    value =
      Enum.reduce_while(0..3, 0, fn offset, acc ->
        case hex_value(:binary.at(binary, index + offset)) do
          :invalid -> {:halt, :invalid}
          digit -> {:cont, acc * 16 + digit}
        end
      end)

    if value == :invalid do
      fail(:invalid_json, "invalid \\u escape hex digit")
    end

    {value, index + 4}
  end

  defp hex_value(digit) when digit >= ?0 and digit <= ?9, do: digit - ?0
  defp hex_value(digit) when digit >= ?A and digit <= ?F, do: digit - ?A + 10
  defp hex_value(digit) when digit >= ?a and digit <= ?f, do: digit - ?a + 10
  defp hex_value(_digit), do: :invalid

  defp parse_number(binary, index) do
    {lexeme, next} = scan_number_lexeme(binary, index, [])

    if not Regex.match?(@number_regex, lexeme) do
      fail(:invalid_json, "invalid JSON number")
    end

    if Regex.match?(@integer_regex, lexeme) and unsafe_integer?(lexeme) do
      fail(:unsafe_integer, "integer exceeds the JSON safe-integer range")
    end

    if not Regex.match?(@integer_regex, lexeme) and not finite_float?(lexeme) do
      fail(:invalid_json, "number exceeds the finite double range")
    end

    next
  end

  defp finite_float?(lexeme) do
    match?({_value, ""}, Float.parse(lexeme))
  end

  defp scan_number_lexeme(binary, index, acc) do
    case peek(binary, index) do
      byte
      when byte in [?-, ?+, ?., ?e, ?E] or (byte >= ?0 and byte <= ?9) ->
        scan_number_lexeme(binary, index + 1, [byte | acc])

      _other ->
        {IO.iodata_to_binary(Enum.reverse(acc)), index}
    end
  end

  defp unsafe_integer?(lexeme) do
    digits = String.trim_leading(lexeme, "-")

    case String.length(digits) - String.length(@max_safe_digits) do
      excess when excess > 0 -> true
      0 -> digits > @max_safe_digits
      _shorter -> false
    end
  end
end

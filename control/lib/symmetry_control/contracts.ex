defmodule SymmetryControl.Contracts.Resolver do
  @moduledoc false

  @behaviour JSV.Resolver

  @schema_base_url "https://symmetry.dev/contracts/generated/schemas/"
  @schema_suffix ".schema.json"

  @impl JSV.Resolver
  def resolve(@schema_base_url <> file, directory) when is_binary(directory) do
    with true <- file == Path.basename(file),
         true <- String.ends_with?(file, @schema_suffix),
         {:ok, body} <- File.read(Path.join(directory, file)),
         {:ok, schema} <- Jason.decode(body) do
      {:normal, schema}
    else
      _other -> {:error, :not_found}
    end
  end

  def resolve(_uri, _directory), do: {:error, :not_found}
end

defmodule SymmetryControl.Contracts do
  @moduledoc """
  Canonical JSON Schema Draft 2020-12 wire contract boundary for every v2 client.

  The pipeline is always: strict raw-JSON scan, JSON decode, then Draft 2020-12
  validation against `contracts/generated/schemas`. Every schema root is built by
  `jsv` at compile time; callers must treat a scan failure as
  `400 malformed_wire_json` and never fall back to a lenient decoder.
  """

  alias SymmetryControl.Contracts.RawJson
  alias SymmetryControl.Contracts.Resolver

  @schema_suffix ".schema.json"
  @schema_directory "generated/schemas"
  @contracts_root [
                    Path.expand("../../../contracts", __DIR__),
                    Path.expand("../../contracts", __DIR__),
                    case System.get_env("SYMMETRY_CONTRACTS_DIR") do
                      value when is_binary(value) and value != "" -> Path.expand(value)
                      _ -> nil
                    end
                  ]
                  |> Enum.reject(&is_nil/1)
                  |> Enum.find(&File.exists?(Path.join(&1, "generated/errors.json")))
                  |> Kernel.||(Path.expand("../../../contracts", __DIR__))
  @default_schema_directory Path.join(@contracts_root, @schema_directory)
  @catalog_file Path.join(@contracts_root, "generated/errors.json")
  @schema_files Path.wildcard(Path.join(@default_schema_directory, "*" <> @schema_suffix))

  # The compiled roots and the error catalog are generated artifacts, so every schema file
  # is a compile-time dependency: regenerating the contract must rebuild this module.
  for file <- [@catalog_file | @schema_files] do
    @external_resource file
  end

  @protocol_version @catalog_file
                    |> File.read!()
                    |> Jason.decode!()
                    |> Map.fetch!("protocol_version")
  @verdict_accepted "accepted"
  @verdict_rejected "rejected"

  @type wire_error :: :invalid_utf8 | :invalid_json | :duplicate_key | :unsafe_integer | :trailing_data | :schema_invalid

  @doc "The single protocol version this release compiles and validates against."
  @spec protocol_version() :: String.t()
  def protocol_version, do: @protocol_version

  @doc "Absolute path of the compiled `contracts/` directory this module was built from."
  @spec contracts_root() :: Path.t()
  def contracts_root, do: @contracts_root

  @default_schemas (for file <- @schema_files, into: %{} do
                      name = String.replace_suffix(Path.basename(file), @schema_suffix, "")

                      {name,
                       file
                       |> File.read!()
                       |> Jason.decode!()
                       |> JSV.build!(
                         formats: true,
                         warnings: :silence,
                         resolver: {Resolver, @default_schema_directory}
                       )}
                    end)

  defp build_root!(schema, directory) do
    JSV.build!(schema, formats: true, warnings: :silence, resolver: {Resolver, directory})
  end

  @spec decode(atom() | String.t(), binary(), Path.t() | nil, keyword()) ::
          {:ok, map()} | {:error, wire_error(), String.t()}
  def decode(schema_name, body, contracts_dir \\ nil, opts \\ []) when is_binary(body) do
    max_bytes = Keyword.get(opts, :max_bytes)

    with :ok <- scan_raw(body, max_bytes),
         {:ok, data} <- decode_json(body),
         :ok <- validate(schema_name, data, contracts_dir) do
      {:ok, data}
    end
  end

  defp scan_raw(body, nil) do
    case RawJson.scan(body) do
      :ok -> :ok
      {:error, {code, message}} -> {:error, code, message}
    end
  end

  defp scan_raw(body, max_bytes) when is_integer(max_bytes) and max_bytes > 0 do
    case RawJson.scan(body, max_bytes) do
      :ok -> :ok
      {:error, {code, message}} -> {:error, code, message}
    end
  end

  defp decode_json(body) do
    case Jason.decode(body) do
      {:ok, data} -> {:ok, data}
      {:error, error} -> {:error, :invalid_json, Exception.message(error)}
    end
  end

  @spec validate(atom() | String.t(), term(), Path.t() | nil) :: :ok | {:error, :schema_invalid, String.t()}
  def validate(schema_name, data, contracts_dir \\ nil) do
    key = schema_key(schema_name)

    case contracts_dir |> schemas!() |> Map.fetch(key) do
      {:ok, root} ->
        case JSV.validate(data, root, cast: false) do
          {:ok, _data} -> :ok
          {:error, %JSV.ValidationError{} = error} -> {:error, :schema_invalid, format_error(error)}
        end

      :error ->
        {:error, :schema_invalid, "unknown contract #{key}"}
    end
  end

  defp format_error(%JSV.ValidationError{} = error) do
    error
    |> JSV.normalize_error()
    |> Jason.encode!()
  end

  @spec schema_key(atom() | String.t()) :: String.t()
  def schema_key(name) when is_atom(name), do: name |> Atom.to_string() |> schema_key()
  def schema_key(name) when is_binary(name), do: String.replace(name, "_", "-")

  @spec schemas!(Path.t() | nil) :: %{String.t() => JSV.Root.t()}
  def schemas!(contracts_dir \\ nil) do
    directory = schema_directory(contracts_dir)

    if compiled_schema_directory?(directory) do
      @default_schemas
    else
      cache_key = {__MODULE__, :resolved_schemas, directory}

      case :persistent_term.get(cache_key, nil) do
        nil ->
          resolved = resolve_directory!(directory)
          :persistent_term.put(cache_key, resolved)
          resolved

        resolved ->
          resolved
      end
    end
  end

  defp schema_directory(nil), do: @default_schema_directory
  defp schema_directory(contracts_dir), do: Path.expand(@schema_directory, Path.expand(contracts_dir))

  # Windows paths are case-insensitive, so a differently cased working directory must still
  # resolve to the roots compiled into this module instead of rebuilding every schema at boot.
  defp compiled_schema_directory?(directory) do
    if match?({:win32, _platform}, :os.type()) do
      String.downcase(directory) == String.downcase(@default_schema_directory)
    else
      directory == @default_schema_directory
    end
  end

  defp resolve_directory!(directory) do
    directory
    |> load_schema_sources!()
    |> Map.new(fn {key, source} -> {key, build_root!(source, directory)} end)
  end

  defp load_schema_sources!(directory) do
    case File.ls(directory) do
      {:ok, names} ->
        names
        |> Enum.filter(&String.ends_with?(&1, @schema_suffix))
        |> Map.new(fn name ->
          key = String.replace_suffix(name, @schema_suffix, "")
          {key, directory |> Path.join(name) |> File.read!() |> Jason.decode!()}
        end)

      {:error, reason} ->
        raise File.Error, reason: reason, action: "list contract schemas", path: directory
    end
  end

  @spec schema_count(Path.t() | nil) :: non_neg_integer()
  def schema_count(contracts_dir \\ nil), do: map_size(schemas!(contracts_dir))

  @spec verify_corpus(Path.t()) :: :ok | {:error, [String.t()]}
  def verify_corpus(contracts_dir) do
    resolved = schemas!(contracts_dir)

    problems =
      verify_raw_corpus!(Path.join([contracts_dir, "fixtures", "raw"])) ++
        verify_schema_corpus!(Path.join([contracts_dir, "fixtures", "schema"]), resolved)

    case problems do
      [] -> :ok
      problems -> {:error, problems}
    end
  end

  @doc """
  Per-fixture verdicts for the whole shared corpus, keyed exactly like the Bun and
  Go runtimes so `contracts/scripts/check.ts` can prove identical classification.
  """
  @spec corpus_verdicts(Path.t()) :: %{String.t() => String.t()}
  def corpus_verdicts(contracts_dir) do
    resolved = schemas!(contracts_dir)
    raw = raw_verdicts(Path.join([contracts_dir, "fixtures", "raw"]))
    Map.merge(raw, schema_verdicts(Path.join([contracts_dir, "fixtures", "schema"]), resolved))
  end

  defp raw_verdicts(directory) do
    for bucket <- ["valid", "invalid"],
        file <- json_files(Path.join(directory, bucket)),
        into: %{} do
      {"raw/#{bucket}/#{Path.basename(file)}", raw_verdict(File.read!(file))}
    end
  end

  defp raw_verdict(body) do
    case RawJson.scan(body) do
      :ok -> "ok"
      {:error, {code, _message}} -> Atom.to_string(code)
    end
  end

  defp schema_verdicts(directory, resolved) do
    for schema_key <- directory |> File.ls!() |> Enum.sort(),
        Map.has_key?(resolved, schema_key),
        bucket <- ["valid", "invalid"],
        file <- json_files(Path.join([directory, schema_key, bucket])),
        into: %{} do
      {"schema/#{schema_key}/#{bucket}/#{Path.basename(file)}",
       schema_verdict(File.read!(file), Map.fetch!(resolved, schema_key))}
    end
  end

  defp schema_verdict(body, root) do
    with :ok <- RawJson.scan(body),
         {:ok, data} <- Jason.decode(body),
         {:ok, _data} <- JSV.validate(data, root, cast: false) do
      @verdict_accepted
    else
      _other -> @verdict_rejected
    end
  end

  defp verify_raw_corpus!(directory) do
    for {bucket, valid?} <- [{"valid", true}, {"invalid", false}],
        file <- json_files(Path.join(directory, bucket)),
        problem <- check_raw(file, valid?) do
      problem
    end
  end

  defp check_raw(file, expected_valid?) do
    result =
      file
      |> File.read!()
      |> RawJson.scan()

    case {expected_valid?, result} do
      {true, :ok} ->
        []

      {true, {:error, {code, _message}}} ->
        ["#{relative(file)}: expected valid wire JSON, got #{code}"]

      {false, {:error, {code, _message}}} ->
        expected = expected_raw_code(Path.basename(file))

        if code == expected do
          []
        else
          ["#{relative(file)}: expected rejection class #{expected}, got #{code}"]
        end

      {false, :ok} ->
        ["#{relative(file)}: expected rejection, got acceptance"]
    end
  end

  defp expected_raw_code(name) do
    cond do
      String.starts_with?(name, "duplicate-key") -> :duplicate_key
      String.starts_with?(name, "invalid-utf8") -> :invalid_utf8
      String.starts_with?(name, "lone-") or String.starts_with?(name, "malformed-surrogate") -> :invalid_utf8
      String.starts_with?(name, "unsafe-") -> :unsafe_integer
      String.starts_with?(name, "trailing-garbage") -> :trailing_data
      String.starts_with?(name, "oversized") -> :payload_too_large
      true -> :invalid_json
    end
  end

  defp verify_schema_corpus!(directory, resolved) do
    for schema_key <- directory |> File.ls!() |> Enum.sort(),
        Map.has_key?(resolved, schema_key),
        {bucket, valid?} <- [{"valid", true}, {"invalid", false}],
        file <- json_files(Path.join([directory, schema_key, bucket])),
        problem <- check_schema(file, valid?, Map.fetch!(resolved, schema_key)) do
      problem
    end
  end

  defp check_schema(file, expected_valid?, root) do
    body = File.read!(file)

    verdict =
      with :ok <- RawJson.scan(body),
           {:ok, data} <- Jason.decode(body) do
        case JSV.validate(data, root, cast: false) do
          {:ok, _data} -> :ok
          {:error, _} -> :invalid
        end
      end

    case {expected_valid?, verdict} do
      {true, :ok} -> []
      {true, other} -> ["#{relative(file)}: expected valid contract, got #{inspect(other)}"]
      {false, :ok} -> ["#{relative(file)}: expected rejection, got acceptance"]
      {false, _other} -> []
    end
  end

  defp json_files(directory) do
    case File.ls(directory) do
      {:ok, names} ->
        names
        |> Enum.filter(&String.ends_with?(&1, ".json"))
        |> Enum.sort()
        |> Enum.map(&Path.join(directory, &1))

      {:error, :enoent} ->
        []
    end
  end

  defp relative(file), do: Path.relative_to_cwd(file)
end

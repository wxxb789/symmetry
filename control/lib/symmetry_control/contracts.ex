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
  @corpus_manifest "generated/corpus-manifest.json"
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

  @doc """
  Checks every fixture of the shared corpus against the verdict
  `generated/corpus-manifest.json` declares for it.
  """
  @spec verify_corpus(Path.t()) :: :ok | {:error, [String.t()]}
  def verify_corpus(contracts_dir) do
    problems =
      for {%{"path" => path, "verdict" => expected}, actual} <- judge_corpus(contracts_dir),
          actual != expected do
        "#{path}: expected #{expected}, got #{actual}"
      end

    case problems do
      [] -> :ok
      problems -> {:error, problems}
    end
  end

  @doc """
  Per-fixture verdicts for the whole shared corpus, keyed like the Bun and Go
  runtimes so `contracts/scripts/lib/parity.ts` can prove identical classification.
  """
  @spec corpus_verdicts(Path.t()) :: %{String.t() => String.t()}
  def corpus_verdicts(contracts_dir) do
    for {%{"key" => key}, verdict} <- judge_corpus(contracts_dir), into: %{}, do: {key, verdict}
  end

  defp judge_corpus(contracts_dir) do
    resolved = schemas!(contracts_dir)

    contracts_dir
    |> Path.join(@corpus_manifest)
    |> File.read!()
    |> Jason.decode!()
    |> Enum.map(fn %{"path" => path} = entry ->
      {entry, verdict(entry, File.read!(Path.join(contracts_dir, path)), resolved)}
    end)
  end

  defp verdict(%{"kind" => "raw"}, body, _resolved) do
    case RawJson.scan(body) do
      :ok -> "ok"
      {:error, {code, _message}} -> Atom.to_string(code)
    end
  end

  defp verdict(%{"kind" => "schema", "schema" => schema}, body, resolved) do
    root = Map.fetch!(resolved, schema)

    with :ok <- RawJson.scan(body),
         {:ok, data} <- Jason.decode(body),
         {:ok, _data} <- JSV.validate(data, root, cast: false) do
      "accepted"
    else
      _other -> "rejected"
    end
  end
end

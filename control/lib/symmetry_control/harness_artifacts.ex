defmodule SymmetryControl.HarnessArtifacts do
  @moduledoc """
  Canonical Team Harness Bundle artifact identity and executable classification.

  Control recomputes both the artifact and manifest digests from the submitted
  bytes with the same length-prefixed encoding the daemon seals with, so a
  publisher cannot store a digest that does not identify what it stored. The
  classifier is deliberately never less strict than the daemon's: content it
  cannot prove inert is reported as executable and needs an explicit
  acknowledgement.
  """

  import Bitwise

  @artifact_digest_encoding "harnesssync/artifact/v2"
  @manifest_digest_encoding "harnesssync/manifest/v2"
  @script_suffixes ~w(.sh .ps1 .py .js .ts .exe .bat .cmd)
  @executable_keys ~w(command args env exec shell script entrypoint hooks pretooluse posttooluse extensions disabledextensions plugins)
  @remote_mcp_keys ~w(url type transport headers name)
  @yaml_inert_scalar_keys ~w(
    model defaultmodel provider thinking thinkinglevel theme servicetier
    hidethinking maxfps motion prepaint notitle spinnerinterval
  )
  @yaml_null_scalars ["NULL", "Null", "null", "~"]
  @yaml_timestamp ~r/^\d{4}-\d{1,2}-\d{1,2}(?:[Tt]\d{1,2}:\d{1,2}:\d{1,2}(?:\.\d{1,9})?(?:Z|[+-]\d{2}:\d{2})| \d{1,2}:\d{1,2}:\d{1,2}(?:\.\d{1,9})?)?$/

  # --- canonical artifact identity -------------------------------------------

  def canonicalize(artifacts) do
    artifacts
    |> Enum.reduce_while({:ok, []}, fn artifact, {:ok, acc} ->
      case canonicalize_artifact(artifact) do
        {:ok, canonical} -> {:cont, {:ok, [canonical | acc]}}
        {:error, reason} -> {:halt, {:error, reason}}
      end
    end)
    |> case do
      {:ok, reversed} -> {:ok, Enum.reverse(reversed)}
      error -> error
    end
  end

  defp canonicalize_artifact(artifact) do
    files = artifact["files"] || []

    case decode_files(files) do
      {:ok, decoded} ->
        canonical =
          artifact
          |> Map.put("files", decoded)
          |> Map.put("managed_keys", Enum.sort(artifact["managed_keys"] || []))
          |> Map.put("credential_references", artifact["credential_references"] || %{})

        digest = artifact_digest(canonical)
        submitted = artifact["content_sha256"] || ""

        if submitted != "" and String.downcase(submitted) != digest do
          {:error, :artifact_digest_mismatch}
        else
          {:ok, Map.put(canonical, "content_sha256", digest)}
        end

      {:error, reason} ->
        {:error, reason}
    end
  end

  defp decode_files(files) do
    files
    |> Enum.reduce_while({:ok, []}, fn file, {:ok, acc} ->
      case Base.decode64(file["content_base64"] || "") do
        {:ok, content} ->
          normalized_mode = normalize_mode(file["mode"])

          normalized =
            file
            |> Map.put("mode", normalized_mode)
            |> Map.put("content", content)

          {:cont, {:ok, [normalized | acc]}}

        :error ->
          {:halt, {:error, :invalid_artifact_content}}
      end
    end)
    |> case do
      {:ok, reversed} -> {:ok, Enum.reverse(reversed)}
      error -> error
    end
  end

  def verify_manifest(_artifacts, nil), do: {:error, :manifest_digest_mismatch}

  def verify_manifest(artifacts, submitted) do
    if String.downcase(submitted) == manifest_digest(artifacts) do
      :ok
    else
      {:error, :manifest_digest_mismatch}
    end
  end

  defp artifact_digest(artifact) do
    state = :crypto.hash_init(:sha256)

    state
    |> write_field(@artifact_digest_encoding)
    |> write_field("id")
    |> write_field(artifact["id"])
    |> write_field("kind")
    |> write_field(artifact["kind"])
    |> write_field("scope")
    |> write_field(artifact["scope"])
    |> write_field("target")
    |> write_field(artifact["target_path"])
    |> write_field("transport")
    |> write_field(String.downcase(artifact["transport"] || ""))
    |> write_field("mixed")
    |> write_field(if(artifact["mixed_config"], do: "1", else: "0"))
    |> write_collection("managed_keys", Enum.sort(artifact["managed_keys"] || []))
    |> write_collection("credential_references", credential_pairs(artifact["credential_references"] || %{}))
    |> write_collection("files", file_tuples(artifact["files"] || []))
    |> finish_digest()
  end

  def manifest_digest(artifacts) do
    tuples =
      artifacts
      |> Enum.sort_by(& &1["id"])
      |> Enum.flat_map(fn artifact ->
        [artifact["id"], artifact["content_sha256"], artifact["kind"], artifact["target_path"]]
      end)

    :sha256
    |> :crypto.hash_init()
    |> write_field(@manifest_digest_encoding)
    |> write_collection("artifacts", tuples)
    |> finish_digest()
  end

  defp credential_pairs(references) do
    references
    |> Enum.sort_by(fn {key, _value} -> key end)
    |> Enum.flat_map(fn {key, value} -> [key, value] end)
  end

  defp file_tuples(files) do
    files
    |> Enum.sort_by(& &1["path"])
    |> Enum.flat_map(fn file ->
      [file["path"], mode_octal(file["mode"]), sha256_hex(file["content"] || "")]
    end)
  end

  defp normalize_mode(mode) when is_integer(mode) do
    perm = mode &&& 0o777
    if perm == 0, do: 0o644, else: perm
  end

  defp normalize_mode(_mode), do: 0o644

  defp mode_octal(mode), do: mode |> normalize_mode() |> Integer.to_string(8)

  defp write_field(state, value) do
    bytes = to_string(value || "")
    state = :crypto.hash_update(state, <<byte_size(bytes)::unsigned-big-64>>)
    :crypto.hash_update(state, bytes)
  end

  defp write_collection(state, tag, values) do
    state = write_field(state, tag)
    state = write_field(state, Integer.to_string(length(values)))
    Enum.reduce(values, state, &write_field(&2, &1))
  end

  defp finish_digest(state), do: state |> :crypto.hash_final() |> Base.encode16(case: :lower)

  defp sha256_hex(value), do: :sha256 |> :crypto.hash(value) |> Base.encode16(case: :lower)

  # wire strips decoded bytes before persistence: the manifest is a JSON
  # document, so only the base64 transport form may be stored, and the digest
  # already binds the exact bytes.
  def wire(artifacts) do
    Enum.map(artifacts, fn artifact ->
      Map.update(artifact, "files", [], fn files ->
        Enum.map(files, &Map.delete(&1, "content"))
      end)
    end)
  end

  # The reviewed preview is the exact tuple a human approves: artifact identity,
  # the base bytes, the readable diff, and the machine patch.
  def proposal_preview_sha256(fields) when is_list(fields) do
    fields
    |> Enum.reduce(:crypto.hash_init(:sha256), &write_field(&2, &1))
    |> finish_digest()
  end

  # --- executable classification ---------------------------------------------

  def executable?(artifacts), do: Enum.any?(artifacts, &artifact_executable?/1)

  @doc """
  Canonical per-artifact executable classifier shared between publication and
  read projections (Fleet UI). Decodes base64 file contents when persisted wire
  artifacts omit raw `content` bytes so classification stays identical to publish.
  """
  def artifact_executable_from_wire?(artifact) when is_map(artifact) do
    files =
      Enum.map(artifact["files"] || [], fn file ->
        cond do
          is_binary(file["content"]) ->
            file

          is_binary(file["content_base64"]) ->
            case Base.decode64(file["content_base64"]) do
              {:ok, decoded} -> Map.put(file, "content", decoded)
              :error -> Map.put(file, "content", "")
            end

          true ->
            file
        end
      end)

    artifact_executable?(Map.put(artifact, "files", files))
  end

  def artifact_executable_from_wire?(_), do: true

  defp artifact_executable?(artifact) do
    (artifact["kind"] == "mcp_server" and not remote_only_mcp?(artifact)) or
      executable_path?(artifact["target_path"]) or
      Enum.any?(artifact["files"] || [], fn file ->
        Bitwise.band(file["mode"] || 0, 0o111) != 0 or
          executable_path?(file["path"]) or
          shebang?(file["content"] || "") or
          config_can_execute?(artifact, file)
      end)
  end

  defp remote_only_mcp?(artifact) do
    String.downcase(artifact["transport"] || "") in ["http", "sse"] and
      Enum.all?(artifact["files"] || [], fn file ->
        case Jason.decode(file["content"] || "") do
          {:ok, document} when is_map(document) -> not document_can_execute?(document)
          _other -> false
        end
      end)
  end

  defp executable_path?(path) when is_binary(path) do
    path |> String.downcase() |> Path.extname() |> Kernel.in(@script_suffixes)
  end

  defp executable_path?(_path), do: false

  defp shebang?(content), do: String.starts_with?(content, "#!")

  # Control never classifies executable content as inert: JSON/TOML configs are
  # gated on any executable directive, and an unparseable config of an
  # executable-capable kind is gated wholesale.
  defp config_can_execute?(artifact, file) do
    content = file["content"] || ""

    cond do
      toml_config?(artifact, file) -> toml_can_execute?(content)
      yaml_config?(artifact, file) -> omp_overlay_can_execute?(content)
      json_config?(artifact, file) -> json_can_execute?(artifact, content)
      true -> false
    end
  end

  defp yaml_config?(artifact, file) do
    Enum.any?([artifact["target_path"], file["path"]], fn path ->
      String.downcase(Path.extname(path || "")) in [".yml", ".yaml"]
    end) or omp_config_overlay?(artifact, file)
  end

  defp omp_config_overlay?(artifact, file) do
    raw_target = artifact["target_path"] || ""
    normalized = raw_target |> String.replace("\\", "/") |> clean_posix_path() |> String.trim_leading("/")

    rel_target =
      cond do
        String.starts_with?(normalized, ".omp/agent/") -> String.replace_prefix(normalized, ".omp/agent/", "")
        String.starts_with?(normalized, ".omp/") -> String.replace_prefix(normalized, ".omp/", "")
        String.starts_with?(normalized, ".agents/") -> String.replace_prefix(normalized, ".agents/", "")
        true -> nil
      end

    if is_nil(rel_target) do
      false
    else
      files = artifact["files"] || []
      is_dir = length(files) > 1 or String.ends_with?(raw_target, "/") or artifact["kind"] == "skill"

      dest_rel =
        if is_dir do
          Path.join(rel_target, String.replace(file["path"] || "", "\\", "/"))
        else
          rel_target
        end

      cleaned = dest_rel |> clean_posix_path() |> String.trim_leading("/") |> String.downcase()
      cleaned in ["config.yml", "config.yaml", "settings.json"]
    end
  end

  defp clean_posix_path(path) do
    path
    |> String.split("/", trim: true)
    |> Enum.reduce([], fn
      ".", acc -> acc
      "..", [_ | rest] -> rest
      "..", [] -> []
      seg, acc -> [seg | acc]
    end)
    |> Enum.reverse()
    |> then(fn
      ["~" | rest] -> Enum.join(rest, "/")
      segs -> Enum.join(segs, "/")
    end)
  end

  # OMP v19.4.9 parses every `--config` overlay (`config.yml`, `config.yaml`,
  # `settings.json`) with YAML.parse regardless of extension or artifact kind.
  # Fail closed unless the document is strict duplicate-free JSON with only
  # allowlisted inert scalar keys, or strict top-level inert scalar YAML.
  defp omp_overlay_can_execute?(content) do
    trimmed = String.trim_leading(content)

    if String.starts_with?(trimmed, "{") do
      case Jason.decode(content) do
        {:ok, document} when is_map(document) ->
          raw_duplicate_json_keys?(content) or not json_object_only_inert_yaml_scalars?(document)

        _other ->
          yaml_can_execute?(content)
      end
    else
      yaml_can_execute?(content)
    end
  end

  defp raw_duplicate_json_keys?(content) do
    # Scan top-level and nested JSON member names, decoding each JSON string
    # literal so escaped spellings such as `"m\u006fdel"` compare equal to
    # `"model"`, matching Go's token-stream decoder.
    ~r/"((?:\\.|[^"\\])*)"\s*:/
    |> Regex.scan(content)
    |> Enum.reduce_while({false, MapSet.new()}, fn [_, raw_key], {_dup, seen} ->
      case Jason.decode("\"#{raw_key}\"") do
        {:ok, decoded} when is_binary(decoded) ->
          if MapSet.member?(seen, decoded) do
            {:halt, {true, seen}}
          else
            {:cont, {false, MapSet.put(seen, decoded)}}
          end

        _other ->
          {:halt, {true, seen}}
      end
    end)
    |> elem(0)
  end

  defp json_object_only_inert_yaml_scalars?(document) when is_map(document) do
    document
    |> Enum.reduce_while({true, MapSet.new()}, fn {key, value}, {_ok, seen} ->
      norm_key = key |> String.downcase() |> String.replace(~r/[_-]/, "")

      cond do
        not Regex.match?(~r/^[A-Za-z0-9_-]+$/, key) ->
          {:halt, {false, seen}}

        norm_key not in @yaml_inert_scalar_keys ->
          {:halt, {false, seen}}

        MapSet.member?(seen, norm_key) ->
          {:halt, {false, seen}}

        not (is_binary(value) or is_boolean(value) or is_number(value)) ->
          {:halt, {false, seen}}

        true ->
          {:cont, {true, MapSet.put(seen, norm_key)}}
      end
    end)
    |> elem(0)
  end

  defp json_config?(artifact, file) do
    Enum.any?([artifact["target_path"], file["path"]], fn path ->
      String.downcase(Path.extname(path || "")) == ".json"
    end) or String.starts_with?(String.trim_leading(file["content"] || ""), ["{", "["])
  end

  defp toml_config?(artifact, file) do
    Enum.any?([artifact["target_path"], file["path"]], fn path ->
      String.downcase(Path.extname(path || "")) == ".toml" or
        String.downcase(Path.basename(path || "")) == "config.toml"
    end) or
      (file["content"] || "")
      |> String.split("\n")
      |> Enum.any?(fn line ->
        trimmed = line |> String.trim() |> String.downcase()
        String.starts_with?(trimmed, "[") and String.contains?(trimmed, "mcp_servers")
      end)
  end

  defp json_can_execute?(artifact, content) do
    case Jason.decode(content) do
      {:ok, document} ->
        document_can_execute?(document) or raw_directive_keys?(content)

      {:error, _reason} ->
        # Unparseable JSON cannot be proven inert. Gate it for executable-capable
        # kinds, matching the daemon's classification.
        artifact["kind"] in ["mcp_server", "profile"] or artifact["mixed_config"] == true
    end
  end

  # Duplicate keys are collapsed by every JSON decoder; a raw directive key
  # anywhere in the document is enough to require the acknowledgement.
  defp raw_directive_keys?(content) do
    Enum.any?(@executable_keys, fn key ->
      Regex.match?(~r/"#{key}"\s*:/i, content)
    end)
  end

  defp document_can_execute?(document) do
    cond do
      is_map(document) ->
        Enum.any?(document, fn {key, value} ->
          lower = String.downcase(key)

          cond do
            lower in @executable_keys -> true
            lower in ["mcpservers", "mcp_servers", "mcp"] -> not remote_mcp_map?(value)
            true -> document_can_execute?(value)
          end
        end)

      is_list(document) ->
        Enum.any?(document, &document_can_execute?/1)

      true ->
        false
    end
  end

  defp remote_mcp_map?(servers) when is_map(servers) do
    Enum.all?(servers, fn {_name, server} -> remote_mcp_server?(server) end)
  end

  defp remote_mcp_map?(_servers), do: false

  defp remote_mcp_server?(server) when is_map(server) do
    keys = server |> Map.keys() |> Enum.map(&String.downcase/1)
    url = server["url"] || server["URL"]

    Enum.all?(keys, &(&1 in @remote_mcp_keys)) and is_binary(url) and
      match?({:ok, %URI{scheme: scheme, host: host}} when scheme in ["http", "https"] and is_binary(host), URI.new(url)) and
      not Enum.any?(keys, &(&1 in @executable_keys))
  end

  defp remote_mcp_server?(_server), do: false

  # A TOML table or assignment naming any executable directive is gated. Any
  # construct this scanner cannot prove inert (arrays of tables, inline tables,
  # multiline strings, duplicate keys, scalar/table prefix conflicts, or any
  # line/value it cannot parse) is gated as well, matching daemon
  # `harnesssync`'s fail-closed `parseSimpleTOML`.
  defp toml_can_execute?(content) do
    content
    |> String.split("\n")
    |> Enum.reduce_while({false, %{}, []}, fn raw, {_exec, nodes, table_parts} ->
      line = raw |> strip_toml_comment() |> String.trim()

      cond do
        line == "" ->
          {:cont, {false, nodes, table_parts}}

        String.starts_with?(line, "[[") ->
          {:halt, {true, nodes, table_parts}}

        String.starts_with?(line, "[") ->
          if String.ends_with?(line, "]") do
            header = line |> String.slice(1..-2//1) |> String.trim()

            case parse_toml_key_path(header) do
              {:ok, parts} ->
                lower_parts = Enum.map(parts, &String.downcase/1)

                case ensure_toml_table_path(nodes, parts) do
                  {:ok, updated_nodes} ->
                    if Enum.any?(lower_parts, &(&1 in ["mcp_servers", "mcpservers", "mcp"] or directive_name?(&1))) do
                      {:halt, {true, updated_nodes, parts}}
                    else
                      {:cont, {false, updated_nodes, parts}}
                    end

                  :conflict ->
                    {:halt, {true, nodes, table_parts}}
                end

              :error ->
                {:halt, {true, nodes, table_parts}}
            end
          else
            {:halt, {true, nodes, table_parts}}
          end

        String.contains?(line, "=") ->
          case split_toml_assignment(line) do
            {:ok, key_raw, value_raw} ->
              with {:ok, parts} <- parse_toml_key_path(key_raw),
                   {:ok, parsed_value} <- parse_toml_scalar_or_array(value_raw),
                   full_parts = table_parts ++ parts,
                   lower_parts = Enum.map(parts, &String.downcase/1),
                   {:ok, updated_nodes} <- insert_toml_leaf(nodes, full_parts) do
                cond do
                  Enum.any?(lower_parts, &(&1 in ["mcp_servers", "mcpservers", "mcp"] or directive_name?(&1))) ->
                    {:halt, {true, updated_nodes, table_parts}}

                  document_can_execute?(parsed_value) ->
                    {:halt, {true, updated_nodes, table_parts}}

                  true ->
                    {:cont, {false, updated_nodes, table_parts}}
                end
              else
                _other -> {:halt, {true, nodes, table_parts}}
              end

            :error ->
              {:halt, {true, nodes, table_parts}}
          end

        true ->
          {:halt, {true, nodes, table_parts}}
      end
    end)
    |> elem(0)
  end

  defp ensure_toml_table_path(nodes, parts) do
    parts
    |> Enum.with_index(1)
    |> Enum.reduce_while({:ok, nodes}, fn {_seg, len}, {:ok, acc} ->
      prefix = Enum.take(parts, len)

      case Map.get(acc, prefix) do
        nil -> {:cont, {:ok, Map.put(acc, prefix, :table)}}
        :table -> {:cont, {:ok, acc}}
        :scalar -> {:halt, :conflict}
      end
    end)
  end

  defp insert_toml_leaf(nodes, full_parts) do
    parent_parts = Enum.drop(full_parts, -1)

    with {:ok, with_parents} <- ensure_toml_table_path(nodes, parent_parts) do
      case Map.get(with_parents, full_parts) do
        nil -> {:ok, Map.put(with_parents, full_parts, :scalar)}
        _existing -> :conflict
      end
    end
  end

  defp strip_toml_comment(line), do: do_strip_toml_comment(line, false, false, false, [])

  defp do_strip_toml_comment(<<>>, _in_basic, _in_lit, _esc, acc), do: acc |> Enum.reverse() |> IO.iodata_to_binary()

  defp do_strip_toml_comment(<<c, rest::binary>>, true, false, true, acc),
    do: do_strip_toml_comment(rest, true, false, false, [c | acc])

  defp do_strip_toml_comment(<<?\\, rest::binary>>, true, false, false, acc),
    do: do_strip_toml_comment(rest, true, false, true, [?\\ | acc])

  defp do_strip_toml_comment(<<?", rest::binary>>, true, false, false, acc),
    do: do_strip_toml_comment(rest, false, false, false, [?" | acc])

  defp do_strip_toml_comment(<<c, rest::binary>>, true, false, false, acc),
    do: do_strip_toml_comment(rest, true, false, false, [c | acc])

  defp do_strip_toml_comment(<<?', rest::binary>>, false, true, false, acc),
    do: do_strip_toml_comment(rest, false, false, false, [?' | acc])

  defp do_strip_toml_comment(<<c, rest::binary>>, false, true, false, acc),
    do: do_strip_toml_comment(rest, false, true, false, [c | acc])

  defp do_strip_toml_comment(<<?#, _rest::binary>>, false, false, false, acc),
    do: acc |> Enum.reverse() |> IO.iodata_to_binary()

  defp do_strip_toml_comment(<<?", rest::binary>>, false, false, false, acc),
    do: do_strip_toml_comment(rest, true, false, false, [?" | acc])

  defp do_strip_toml_comment(<<?', rest::binary>>, false, false, false, acc),
    do: do_strip_toml_comment(rest, false, true, false, [?' | acc])

  defp do_strip_toml_comment(<<c, rest::binary>>, false, false, false, acc),
    do: do_strip_toml_comment(rest, false, false, false, [c | acc])

  defp split_toml_assignment(line), do: find_toml_equals(line, false, false, false, 0)

  defp find_toml_equals(line, _in_basic, _in_lit, _esc, idx) when idx >= byte_size(line), do: :error

  defp find_toml_equals(line, in_basic, in_lit, esc, idx) do
    ch = :binary.at(line, idx)

    cond do
      in_basic and esc ->
        find_toml_equals(line, true, false, false, idx + 1)

      in_basic and ch == ?\\ ->
        find_toml_equals(line, true, false, true, idx + 1)

      in_basic and ch == ?" ->
        find_toml_equals(line, false, false, false, idx + 1)

      in_basic ->
        find_toml_equals(line, true, false, false, idx + 1)

      in_lit and ch == ?' ->
        find_toml_equals(line, false, false, false, idx + 1)

      in_lit ->
        find_toml_equals(line, false, true, false, idx + 1)

      ch == ?" ->
        find_toml_equals(line, true, false, false, idx + 1)

      ch == ?' ->
        find_toml_equals(line, false, true, false, idx + 1)

      ch == ?= and idx > 0 ->
        key = line |> binary_part(0, idx) |> String.trim()
        value = line |> binary_part(idx + 1, byte_size(line) - idx - 1) |> String.trim()
        {:ok, key, value}

      true ->
        find_toml_equals(line, false, false, false, idx + 1)
    end
  end

  defp parse_toml_key_path(""), do: :error

  defp parse_toml_key_path(raw) do
    parts =
      raw
      |> String.split(".")
      |> Enum.map(&String.trim/1)

    if Enum.any?(parts, &(&1 == "")) do
      :error
    else
      parts
      |> Enum.reduce_while({:ok, []}, fn part, {:ok, acc} ->
        case parse_toml_key_segment(part) do
          {:ok, decoded} -> {:cont, {:ok, [decoded | acc]}}
          :error -> {:halt, :error}
        end
      end)
      |> case do
        {:ok, reversed} -> {:ok, Enum.reverse(reversed)}
        :error -> :error
      end
    end
  end

  defp parse_toml_key_segment(segment) do
    cond do
      String.starts_with?(segment, "\"") and String.ends_with?(segment, "\"") ->
        case Jason.decode(segment) do
          {:ok, decoded} when is_binary(decoded) -> {:ok, decoded}
          _other -> :error
        end

      String.starts_with?(segment, "'") and String.ends_with?(segment, "'") and byte_size(segment) >= 2 ->
        inner = binary_part(segment, 1, byte_size(segment) - 2)
        if String.contains?(inner, "'"), do: :error, else: {:ok, inner}

      Regex.match?(~r/^[A-Za-z0-9_-]+$/, segment) ->
        {:ok, segment}

      true ->
        :error
    end
  end

  # Accepts only the exact safe subset of single-line TOML values that daemon
  # `parseTOMLValue` accepts: basic/literal strings (non-multiline), booleans,
  # integers/floats, and JSON-compatible flat arrays. Inline tables (`{ ... }`),
  # multiline strings (`"""` / `'''`), and any other syntax return `:error` so
  # the caller fails closed as executable.
  defp parse_toml_scalar_or_array(""), do: :error

  defp parse_toml_scalar_or_array(raw) do
    cond do
      String.starts_with?(raw, ~s(""")) or String.starts_with?(raw, "'''") ->
        :error

      String.starts_with?(raw, "\"") ->
        case Jason.decode(raw) do
          {:ok, s} when is_binary(s) -> {:ok, s}
          _other -> :error
        end

      String.starts_with?(raw, "'") and byte_size(raw) >= 2 and String.ends_with?(raw, "'") ->
        inner = binary_part(raw, 1, byte_size(raw) - 2)
        if String.contains?(inner, "'"), do: :error, else: {:ok, inner}

      raw == "true" ->
        {:ok, true}

      raw == "false" ->
        {:ok, false}

      String.starts_with?(raw, "[") and String.ends_with?(raw, "]") ->
        case Jason.decode(raw) do
          {:ok, arr} when is_list(arr) -> {:ok, arr}
          _other -> :error
        end

      true ->
        case Integer.parse(raw) do
          {n, ""} ->
            {:ok, n}

          _other ->
            case Float.parse(raw) do
              {f, ""} -> {:ok, f}
              _other -> :error
            end
        end
    end
  end

  defp directive_name?(name) when is_binary(name) do
    name in @executable_keys
  end

  defp directive_name?(_name), do: false

  # Conservative YAML classifier matching daemon `yamlConfigCanExecute`:
  # only top-level `key: scalar` assignments for explicitly inert scalar keys
  # are classified inert; any nested map/list (such as OMP `extensions:`),
  # unknown key, flow collection, block scalar, anchor, directive, or duplicate
  # key fails closed as executable.
  defp yaml_can_execute?(content) do
    if String.contains?(content, ["\u0085", "\u2028", "\u2029"]) do
      true
    else
      content
      |> String.replace("\r\n", "\n")
      |> String.replace("\r", "\n")
      |> String.split("\n")
      |> yaml_lines_can_execute?()
    end
  end

  defp yaml_lines_can_execute?(lines) do
    lines
    |> Enum.reduce_while({false, MapSet.new()}, fn raw_line, {_exec, seen} ->
      trimmed_right = String.trim_trailing(raw_line, " \t")
      trimmed = String.trim(trimmed_right)

      cond do
        trimmed == "" or String.starts_with?(trimmed, "#") ->
          {:cont, {false, seen}}

        String.starts_with?(raw_line, [" ", "\t", "-", "%"]) or trimmed in ["---", "..."] ->
          {:halt, {true, seen}}

        true ->
          case :binary.match(trimmed_right, ":") do
            {colon_idx, 1} when colon_idx > 0 ->
              key = trimmed_right |> binary_part(0, colon_idx) |> String.trim()
              rest = binary_part(trimmed_right, colon_idx + 1, byte_size(trimmed_right) - colon_idx - 1)
              norm_key = key |> String.downcase() |> String.replace(~r/[_-]/, "")

              cond do
                not Regex.match?(~r/^[A-Za-z0-9_-]+$/, key) ->
                  {:halt, {true, seen}}

                norm_key not in @yaml_inert_scalar_keys ->
                  {:halt, {true, seen}}

                MapSet.member?(seen, norm_key) ->
                  {:halt, {true, seen}}

                not String.starts_with?(rest, [" ", "\t"]) ->
                  {:halt, {true, seen}}

                true ->
                  val = rest |> strip_yaml_inline_comment() |> String.trim()

                  if safe_yaml_inline_scalar?(val) do
                    {:cont, {false, MapSet.put(seen, norm_key)}}
                  else
                    {:halt, {true, seen}}
                  end
              end

            _other ->
              {:halt, {true, seen}}
          end
      end
    end)
    |> elem(0)
  end

  defp strip_yaml_inline_comment(raw), do: do_strip_yaml_comment(raw, false, false, false, nil, [])

  defp do_strip_yaml_comment(<<>>, _in_d, _in_s, _esc, _prev, acc), do: acc |> Enum.reverse() |> IO.iodata_to_binary()

  defp do_strip_yaml_comment(<<c, rest::binary>>, true, false, true, _prev, acc),
    do: do_strip_yaml_comment(rest, true, false, false, c, [c | acc])

  defp do_strip_yaml_comment(<<?\\, rest::binary>>, true, false, false, _prev, acc),
    do: do_strip_yaml_comment(rest, true, false, true, ?\\, [?\\ | acc])

  defp do_strip_yaml_comment(<<?", rest::binary>>, true, false, false, _prev, acc),
    do: do_strip_yaml_comment(rest, false, false, false, ?", [?" | acc])

  defp do_strip_yaml_comment(<<c, rest::binary>>, true, false, false, _prev, acc),
    do: do_strip_yaml_comment(rest, true, false, false, c, [c | acc])

  defp do_strip_yaml_comment(<<?', rest::binary>>, false, true, false, _prev, acc),
    do: do_strip_yaml_comment(rest, false, false, false, ?', [?' | acc])

  defp do_strip_yaml_comment(<<c, rest::binary>>, false, true, false, _prev, acc),
    do: do_strip_yaml_comment(rest, false, true, false, c, [c | acc])

  defp do_strip_yaml_comment(<<?#, _rest::binary>>, false, false, false, prev, acc) when prev in [nil, ?\s, ?\t],
    do: acc |> Enum.reverse() |> IO.iodata_to_binary()

  defp do_strip_yaml_comment(<<?", rest::binary>>, false, false, false, _prev, acc),
    do: do_strip_yaml_comment(rest, true, false, false, ?", [?" | acc])

  defp do_strip_yaml_comment(<<?', rest::binary>>, false, false, false, _prev, acc),
    do: do_strip_yaml_comment(rest, false, true, false, ?', [?' | acc])

  defp do_strip_yaml_comment(<<c, rest::binary>>, false, false, false, _prev, acc),
    do: do_strip_yaml_comment(rest, false, false, false, c, [c | acc])

  defp safe_yaml_inline_scalar?(""), do: false

  defp safe_yaml_inline_scalar?(val) do
    first = :binary.at(val, 0)

    cond do
      val in @yaml_null_scalars or Regex.match?(@yaml_timestamp, val) ->
        false

      first in [?[, ?{, ?|, ?>, ?&, ?*, ?!, ??, ?%, ?@, ?`] ->
        false

      first == ?" ->
        byte_size(val) >= 2 and String.ends_with?(val, "\"") and
          valid_double_quoted_inner?(binary_part(val, 1, byte_size(val) - 2), false)

      first == ?' ->
        byte_size(val) >= 2 and String.ends_with?(val, "'") and
          not String.contains?(binary_part(val, 1, byte_size(val) - 2), "'")

      true ->
        not String.contains?(val, ["[", "]", "{", "}", "\t", "\r", "\n", ": "]) and
          not String.ends_with?(val, ":")
    end
  end

  defp valid_double_quoted_inner?(<<>>, esc), do: not esc
  defp valid_double_quoted_inner?(<<_c, rest::binary>>, true), do: valid_double_quoted_inner?(rest, false)
  defp valid_double_quoted_inner?(<<?\\, rest::binary>>, false), do: valid_double_quoted_inner?(rest, true)
  defp valid_double_quoted_inner?(<<?", _rest::binary>>, false), do: false
  defp valid_double_quoted_inner?(<<_c, rest::binary>>, false), do: valid_double_quoted_inner?(rest, false)
end

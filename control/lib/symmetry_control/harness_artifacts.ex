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
  @executable_keys ~w(command args env exec shell script entrypoint hooks pretooluse posttooluse)
  @remote_mcp_keys ~w(url type transport headers name)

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
          {:cont, {:ok, [Map.put(file, "content", content) | acc]}}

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

  defp mode_octal(nil), do: "0"
  defp mode_octal(mode) when is_integer(mode), do: Integer.to_string(mode &&& 0o777, 8)
  defp mode_octal(_mode), do: "0"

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
      json_config?(artifact, file) -> json_can_execute?(artifact, content)
      true -> false
    end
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
  # or a line it cannot parse) is gated as well.
  defp toml_can_execute?(content) do
    content
    |> String.split("\n")
    |> Enum.reduce_while(false, fn raw, _acc ->
      line = raw |> strip_toml_comment() |> String.trim()

      cond do
        line == "" ->
          {:cont, false}

        String.starts_with?(line, "[[") ->
          {:halt, true}

        String.starts_with?(line, "[") ->
          header = line |> String.trim_trailing("]") |> String.trim_leading("[") |> String.downcase()

          if String.contains?(header, "mcp_servers") or directive_name?(header) do
            {:halt, true}
          else
            {:cont, false}
          end

        String.contains?(line, "=") ->
          [key | _rest] = String.split(line, "=", parts: 2)
          key = key |> String.trim() |> String.downcase()

          if directive_name?(key) or directive_name?(List.last(String.split(key, "."))),
            do: {:halt, true},
            else: {:cont, false}

        true ->
          {:halt, true}
      end
    end)
  end

  defp strip_toml_comment(line) do
    case String.split(line, "#", parts: 2) do
      [code, _comment] -> code
      [code] -> code
    end
  end

  defp directive_name?(name) when is_binary(name) do
    Enum.any?(@executable_keys, &String.contains?(name, &1))
  end

  defp directive_name?(_name), do: false
end

defmodule SymmetryControl.TestSupport.TlsFixtures do
  @moduledoc false

  @key {__MODULE__, :certificates}

  @doc """
  Mints one throwaway CA, a matching server certificate and two deliberately
  mismatched certificates. The material is generated once per test run with the
  `openssl` CLI, which both CI and developer hosts provide.
  """
  def certificates do
    case :persistent_term.get(@key, nil) do
      nil ->
        certificates = build!()
        :persistent_term.put(@key, certificates)
        certificates

      certificates ->
        certificates
    end
  end

  defp build! do
    openssl = System.find_executable("openssl") || raise "openssl CLI is required for the TLS tests"
    directory = Path.join(System.tmp_dir!(), "symmetry-tls-#{System.unique_integer([:positive])}")
    File.mkdir_p!(directory)

    trusted_ca = certificate_authority!(openssl, directory, "trusted-ca", "Symmetry Test Root CA")
    untrusted_ca = certificate_authority!(openssl, directory, "untrusted-ca", "Symmetry Test Other CA")

    %{
      directory: directory,
      openssl: openssl,
      trusted_ca: trusted_ca.cert,
      untrusted_ca: untrusted_ca.cert,
      server: sign_server!(openssl, directory, "server", trusted_ca, ["localhost", "127.0.0.1"]),
      mismatched: sign_server!(openssl, directory, "mismatched", trusted_ca, ["not-the-database.invalid"])
    }
  end

  defp certificate_authority!(openssl, directory, name, common_name) do
    cert = Path.join(directory, "#{name}.crt")
    key = Path.join(directory, "#{name}.key")

    run!(openssl, [
      "req",
      "-x509",
      "-newkey",
      "rsa:2048",
      "-nodes",
      "-keyout",
      key,
      "-out",
      cert,
      "-days",
      "2",
      "-sha256",
      "-subj",
      "/CN=#{common_name}",
      "-addext",
      "basicConstraints=critical,CA:TRUE",
      "-addext",
      "keyUsage=critical,keyCertSign,cRLSign"
    ])

    %{cert: cert, key: key}
  end

  defp sign_server!(openssl, directory, name, authority, hostnames) do
    cert = Path.join(directory, "#{name}.crt")
    key = Path.join(directory, "#{name}.key")
    request = Path.join(directory, "#{name}.csr")
    extensions = Path.join(directory, "#{name}.ext")

    File.write!(
      extensions,
      Enum.join(
        [
          "basicConstraints=critical,CA:FALSE",
          "keyUsage=critical,digitalSignature,keyEncipherment",
          "extendedKeyUsage=serverAuth",
          "subjectAltName=#{Enum.map_join(hostnames, ",", &san(&1))}",
          ""
        ],
        "\n"
      )
    )

    run!(openssl, ["genpkey", "-algorithm", "RSA", "-pkeyopt", "rsa_keygen_bits:2048", "-out", key])
    run!(openssl, ["req", "-new", "-key", key, "-out", request, "-subj", "/CN=#{san_name(hostnames)}"])

    run!(openssl, [
      "x509",
      "-req",
      "-in",
      request,
      "-CA",
      authority.cert,
      "-CAkey",
      authority.key,
      "-CAcreateserial",
      "-out",
      cert,
      "-days",
      "2",
      "-sha256",
      "-extfile",
      extensions
    ])

    %{cert: cert, key: key}
  end

  defp san(host) do
    case :inet.parse_address(String.to_charlist(host)) do
      {:ok, _address} -> "IP:#{host}"
      {:error, _reason} -> "DNS:#{host}"
    end
  end

  defp san_name([host | _rest]), do: String.replace(host, ":", "-")

  defp run!(openssl, args) do
    case System.cmd(openssl, args, stderr_to_stdout: true) do
      {_output, 0} -> :ok
      {output, status} -> raise "openssl #{hd(args)} failed (#{status}): #{output}"
    end
  end
end

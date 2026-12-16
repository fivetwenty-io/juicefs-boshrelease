require 'rspec'
require 'yaml'
require 'json'
require 'bosh/template/test'

FAKE_CERT = "-----BEGIN CERTIFICATE-----\nMIIBfake\n-----END CERTIFICATE-----\n".freeze
FAKE_KEY  = "-----BEGIN PRIVATE KEY-----\nMIIBfake\n-----END PRIVATE KEY-----\n".freeze
FAKE_CA   = "-----BEGIN CERTIFICATE-----\nMIIBfakeca\n-----END CERTIFICATE-----\n".freeze

# Obviously symbolic placeholders, built from the property names.
SECRETS = {
  'meta_password'   => 'test-meta-password-placeholder',
  'access_key'      => 'test-access-key-placeholder',
  'secret_key'      => 'test-secret-key-placeholder',
  'root_user'       => 'test-root-user-placeholder',
  'root_password'   => 'test-root-password-placeholder',
  'webdav_user'     => 'test-webdav-user-placeholder',
  'webdav_password' => 'test-webdav-password-placeholder',
  'passphrase'      => 'test-passphrase-placeholder'
}.freeze

module JuicefsHelpers
  # The consumer name that every job of ours gives the juicefs_mount link,
  # which is the name the volume driver already uses.
  LINK_NAME = 'juicefs_volume'.freeze

  def release
    @release ||= Bosh::Template::Test::ReleaseDir.new(File.join(File.dirname(__FILE__), '..'))
  end

  # The properties that upstream's juicefs-volume job publishes through the
  # juicefs_mount link, and that a manifest sets on a consumer without a link.
  def volume_properties
    { 'juicefs' => {
      'volume' => { 'name' => 'test-volume', 'mount_point' => '/var/vcap/data/juicefs-volume/mount' },
      'metadata' => { 'type' => 'postgres', 'host' => '10.0.0.9', 'port' => 5432, 'database' => 'juicefs',
                      'user' => 'juicefs', 'password' => SECRETS['meta_password'], 'options' => 'sslmode=disable' },
      'storage' => { 'type' => 's3', 'bucket' => 'https://10.0.0.10:9000/juicefs',
                     'access_key' => SECRETS['access_key'], 'secret_key' => SECRETS['secret_key'],
                     'ca_cert' => FAKE_CA }
    } }
  end

  def juicefs_link(props = {}, addresses = ['10.0.0.1'])
    instances = addresses.each_with_index.map do |addr, i|
      Bosh::Template::Test::LinkInstance.new(id: "vol-#{i}", index: i, address: addr)
    end
    [Bosh::Template::Test::Link.new(name: LINK_NAME, instances: instances,
                                    properties: deep_merge(volume_properties, props))]
  end

  def instance_spec(address = '10.0.0.1')
    Bosh::Template::Test::InstanceSpec.new(id: 'node-0', index: 0, address: address, ip: address)
  end

  # Plain properties that stand in for the link.
  def plain(extra = {})
    deep_merge(volume_properties, extra)
  end

  def deep_merge(a, b)
    a.merge(b) { |_k, x, y| x.is_a?(Hash) && y.is_a?(Hash) ? deep_merge(x, y) : y }
  end

  # Every non-comment line: the command lines a process would carry.
  def command_text(rendered)
    rendered.lines.reject { |l| l.strip.start_with?('#') }.join
  end
end

RSpec.configure { |c| c.include JuicefsHelpers }

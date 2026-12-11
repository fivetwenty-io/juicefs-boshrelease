require 'spec_helper'

# The gateway, WebDAV, and mount jobs share one rule for finding the volume,
# so each example group runs the same checks.
shared_examples 'a link consumer' do |job_name, script, extra_props|
  let(:job) { release.job(job_name) }
  let(:template) { job.template(script) }
  let(:extra) { extra_props }

  def merged(props)
    deep_merge(props, extra)
  end

  it 'reads the volume and the metadata engine from the link' do
    out = template.render(merged({}), consumes: juicefs_link, spec: instance_spec)
    expect(out).to include("'postgres://juicefs@10.0.0.9:5432/juicefs'")
  end

  it 'falls back to its own plain properties without a link' do
    out = template.render(merged(plain('meta_url' => 'postgres://juicefs@10.0.0.77:5432/other')), spec: instance_spec)
    expect(out).to include("'postgres://juicefs@10.0.0.77:5432/other'")
  end

  it 'prefers the link over the plain properties' do
    out = template.render(merged(plain('meta_url' => 'postgres://juicefs@10.0.0.77:5432/other')),
                          consumes: juicefs_link, spec: instance_spec)
    expect(out).to include('10.0.0.9')
    expect(out).not_to include('10.0.0.77')
  end

  it 'refuses to render with neither a link nor properties' do
    expect { template.render(merged({}), spec: instance_spec) }.to raise_error(/juicefs.volume_name is not set/)
  end

  it 'refuses a metadata URL that carries a password' do
    bad = merged(plain('meta_url' => 'mysql://juicefs:hunter2@10.0.0.9:3306/juicefs'))
    expect { template.render(bad, spec: instance_spec) }.to raise_error(/contains a password/)
  end

  it 'refuses an invalid volume name' do
    expect { template.render(merged(plain('volume_name' => 'x')), spec: instance_spec) }.to raise_error(/not a valid volume name/)
  end

  it 'puts no secret on any command line' do
    out = command_text(template.render(merged({}), consumes: juicefs_link, spec: instance_spec))
    SECRETS.each_value { |v| expect(out).not_to include(v) }
  end
end

describe 'juicefs-gateway' do
  let(:gw) { { 'juicefs' => { 'gateway' => { 'root_user' => SECRETS['root_user'], 'root_password' => SECRETS['root_password'] } } } }

  describe 'bin/run' do
    include_examples 'a link consumer', 'juicefs-gateway', 'bin/run',
                     { 'juicefs' => { 'gateway' => { 'root_user' => SECRETS['root_user'], 'root_password' => SECRETS['root_password'] } } }

    let(:template) { release.job('juicefs-gateway').template('bin/run') }

    it 'passes the flags that every process needs' do
      out = template.render(gw, consumes: juicefs_link, spec: instance_spec)
      expect(out).to include('--no-agent', '--no-usage-report', '--metrics \'127.0.0.1:9567\'', '--cache-dir')
      expect(out).to include("'0.0.0.0:9000'")
      expect(out).to include('--backup-meta 3600s')
      expect(out).not_to include('--no-bgjob')
    end

    it 'turns the background jobs off and brackets IPv6 listen addresses' do
      props = deep_merge(gw, 'juicefs' => { 'gateway' => { 'background_jobs' => false, 'bind_address' => '::' } })
      out = template.render(props, consumes: juicefs_link, spec: instance_spec)
      expect(out).to include('--no-bgjob')
      expect(out).to include("'[::]:9000'")
    end

    it 'refuses half of a TLS key pair' do
      props = deep_merge(gw, 'juicefs' => { 'gateway' => { 'tls' => { 'certificate' => FAKE_CERT } } })
      expect { template.render(props, consumes: juicefs_link, spec: instance_spec) }.to raise_error(/juicefs.gateway.tls.key is not/)
      props = deep_merge(gw, 'juicefs' => { 'gateway' => { 'tls' => { 'key' => FAKE_KEY } } })
      expect { template.render(props, consumes: juicefs_link, spec: instance_spec) }.to raise_error(/juicefs.gateway.tls.certificate is not/)
    end
  end

  describe 'config/env.sh' do
    let(:template) { release.job('juicefs-gateway').template('config/env.sh') }

    it 'exports every secret under its upstream variable name' do
      link = juicefs_link('encryption' => { 'passphrase' => SECRETS['passphrase'] })
      out = template.render(gw, consumes: link, spec: instance_spec)
      expect(out).to include("export META_PASSWORD='#{SECRETS['meta_password']}'")
      expect(out).to include("export MINIO_ROOT_USER='#{SECRETS['root_user']}'")
      expect(out).to include("export MINIO_ROOT_PASSWORD='#{SECRETS['root_password']}'")
      expect(out).to include("export JFS_RSA_PASSPHRASE='#{SECRETS['passphrase']}'")
    end

    it 'refuses a short root user and a short root password' do
      short = { 'juicefs' => { 'gateway' => { 'root_user' => 'ab', 'root_password' => SECRETS['root_password'] } } }
      expect { template.render(short, consumes: juicefs_link, spec: instance_spec) }.to raise_error(/root_user/)
      short = { 'juicefs' => { 'gateway' => { 'root_user' => SECRETS['root_user'], 'root_password' => 'short' } } }
      expect { template.render(short, consumes: juicefs_link, spec: instance_spec) }.to raise_error(/root_password/)
    end

    it 'falls back to plain properties for the metadata password' do
      out = template.render(deep_merge(gw, plain('meta_password' => 'test-plain-meta-password-placeholder')), spec: instance_spec)
      expect(out).to include("export META_PASSWORD='test-plain-meta-password-placeholder'")
    end
  end

  describe 'config/bpm.yml' do
    let(:template) { release.job('juicefs-gateway').template('config/bpm.yml') }

    it 'carries no secret and runs the wrapper' do
      out = template.render(gw, consumes: juicefs_link, spec: instance_spec)
      SECRETS.each_value { |v| expect(out).not_to include(v) }
      process = YAML.safe_load(out)['processes'][0]
      expect(process['executable']).to eq('/var/vcap/jobs/juicefs-gateway/bin/run')
      expect(process['ephemeral_disk']).to eq(true)
    end

    it 'refuses half of a TLS key pair' do
      props = deep_merge(gw, 'juicefs' => { 'gateway' => { 'tls' => { 'key' => FAKE_KEY } } })
      expect { template.render(props, consumes: juicefs_link, spec: instance_spec) }.to raise_error(/juicefs.gateway.tls.certificate is not/)
    end
  end

  describe 'bin/pre-start' do
    let(:template) { release.job('juicefs-gateway').template('bin/pre-start') }

    it 'installs the pair where the embedded MinIO code looks for it' do
      props = deep_merge(gw, 'juicefs' => { 'gateway' => { 'tls' => { 'certificate' => FAKE_CERT, 'key' => FAKE_KEY } } })
      out = template.render(props, consumes: juicefs_link, spec: instance_spec)
      expect(out).to include('public.crt', 'private.key', '.minio/certs')
    end

    it 'installs nothing for plain HTTP' do
      out = template.render(gw, consumes: juicefs_link, spec: instance_spec)
      expect(out).not_to include('install -o vcap -g vcap -m 0644 "${JOB_DIR}/tls/certificate.pem"')
    end
  end

  describe 'tls/key.pem' do
    let(:template) { release.job('juicefs-gateway').template('tls/key.pem') }

    it 'ends with exactly one newline, because the embedded MinIO code refuses a key with trailing data' do
      props = deep_merge(gw, 'juicefs' => { 'gateway' => { 'tls' => { 'certificate' => FAKE_CERT, 'key' => FAKE_KEY } } })
      expect(template.render(props, consumes: juicefs_link, spec: instance_spec)).to eq(FAKE_KEY)
    end
  end
end

describe 'juicefs-webdav' do
  let(:dav) { { 'juicefs' => { 'webdav' => { 'user' => SECRETS['webdav_user'], 'password' => SECRETS['webdav_password'] } } } }

  describe 'bin/run' do
    include_examples 'a link consumer', 'juicefs-webdav', 'bin/run',
                     { 'juicefs' => { 'webdav' => { 'user' => SECRETS['webdav_user'], 'password' => SECRETS['webdav_password'] } } }

    let(:template) { release.job('juicefs-webdav').template('bin/run') }

    it 'passes the flags that every process needs' do
      out = template.render(dav, consumes: juicefs_link, spec: instance_spec)
      expect(out).to include('--no-agent', '--no-usage-report', "--metrics '127.0.0.1:9568'", '--no-bgjob')
      expect(out).to include("'0.0.0.0:9007'")
      expect(out).not_to include('--cert-file')
    end

    it 'passes the TLS pair by file path' do
      props = deep_merge(dav, 'juicefs' => { 'webdav' => { 'tls' => { 'certificate' => FAKE_CERT, 'key' => FAKE_KEY } } })
      out = template.render(props, consumes: juicefs_link, spec: instance_spec)
      expect(out).to include('--cert-file /var/vcap/data/juicefs-webdav/tls/server.crt')
      expect(out).to include('--key-file /var/vcap/data/juicefs-webdav/tls/server.key')
      expect(out).not_to include('BEGIN')
    end

    it 'refuses half of a TLS key pair' do
      props = deep_merge(dav, 'juicefs' => { 'webdav' => { 'tls' => { 'certificate' => FAKE_CERT } } })
      expect { template.render(props, consumes: juicefs_link, spec: instance_spec) }.to raise_error(/juicefs.webdav.tls.key is not/)
    end
  end

  describe 'config/env.sh' do
    let(:template) { release.job('juicefs-webdav').template('config/env.sh') }

    it 'exports the WebDAV credentials' do
      out = template.render(dav, consumes: juicefs_link, spec: instance_spec)
      expect(out).to include("export WEBDAV_USER='#{SECRETS['webdav_user']}'")
      expect(out).to include("export WEBDAV_PASSWORD='#{SECRETS['webdav_password']}'")
    end

    it 'refuses a missing credential unless anonymous access is allowed' do
      expect { template.render({}, consumes: juicefs_link, spec: instance_spec) }.to raise_error(/juicefs.webdav.user/)
      anon = { 'juicefs' => { 'webdav' => { 'allow_anonymous' => true } } }
      out = template.render(anon, consumes: juicefs_link, spec: instance_spec)
      expect(out).not_to include('WEBDAV_USER')
    end
  end

  describe 'config/bpm.yml' do
    let(:template) { release.job('juicefs-webdav').template('config/bpm.yml') }

    it 'refuses half of a TLS key pair' do
      props = deep_merge(dav, 'juicefs' => { 'webdav' => { 'tls' => { 'key' => FAKE_KEY } } })
      expect { template.render(props, consumes: juicefs_link, spec: instance_spec) }.to raise_error(/juicefs.webdav.tls.certificate is not/)
    end

    it 'carries no secret' do
      out = template.render(dav, consumes: juicefs_link, spec: instance_spec)
      SECRETS.each_value { |v| expect(out).not_to include(v) }
      expect(YAML.safe_load(out)['processes'][0]['name']).to eq('juicefs-webdav')
    end
  end
end

describe 'juicefs-mount' do
  describe 'bin/ctl' do
    include_examples 'a link consumer', 'juicefs-mount', 'bin/ctl', {}

    let(:template) { release.job('juicefs-mount').template('bin/ctl') }

    it 'runs a foreground mount with every flag that a process needs' do
      out = template.render({}, consumes: juicefs_link, spec: instance_spec)
      expect(out).to include('--no-agent', '--no-usage-report', '--no-syslog', "--metrics '127.0.0.1:9569'", '--no-bgjob')
      expect(out).to include('--cache-dir "${DATA_DIR}/cache"')
      expect(out).to include('exec /var/vcap/packages/juicefs/bin/juicefs')
      expect(out).to include('STOP_TIMEOUT=120')
      expect(out).not_to match(/\s-d\s/)
    end

    it 'sends TERM on stop before it falls back to a lazy unmount and KILL' do
      out = template.render({}, consumes: juicefs_link, spec: instance_spec)
      expect(out.index('kill -TERM')).to be < out.index('did not exit within')
      expect(out.index('did not exit within')).to be < out.index('kill -KILL')
    end

    it 'adds the optional flags when they are set' do
      props = { 'juicefs' => { 'mount' => { 'read_only' => true, 'subdir' => '/data', 'writeback' => true } } }
      out = template.render(props, consumes: juicefs_link, spec: instance_spec)
      expect(out).to include('--read-only', "--subdir '/data'", '--writeback')
    end
  end

  describe 'tls/key.pem' do
    let(:template) { release.job('juicefs-webdav').template('tls/key.pem') }

    it 'ends with exactly one newline' do
      props = deep_merge(dav, 'juicefs' => { 'webdav' => { 'tls' => { 'certificate' => FAKE_CERT, 'key' => FAKE_KEY } } })
      expect(template.render(props, consumes: juicefs_link, spec: instance_spec)).to eq(FAKE_KEY)
    end
  end

  describe 'bin/pre-start' do
    let(:template) { release.job('juicefs-mount').template('bin/pre-start') }

    it 'checks /dev/fuse' do
      expect(template.render({}, consumes: juicefs_link, spec: instance_spec)).to include('/dev/fuse')
    end

    it 'refuses a stop timeout that monit would cut short' do
      [30, 241].each do |n|
        props = { 'juicefs' => { 'mount' => { 'stop_timeout_secs' => n } } }
        expect { template.render(props, consumes: juicefs_link, spec: instance_spec) }.to raise_error(/stop_timeout_secs/)
      end
    end

    it 'refuses a relative mount point' do
      props = { 'juicefs' => { 'mount' => { 'point' => 'mnt' } } }
      expect { template.render(props, consumes: juicefs_link, spec: instance_spec) }.to raise_error(/absolute path/)
    end
  end

  describe 'config/env.sh' do
    let(:template) { release.job('juicefs-mount').template('config/env.sh') }

    it 'holds the metadata password and nothing from the object store' do
      out = template.render({}, consumes: juicefs_link, spec: instance_spec)
      expect(out).to include("export META_PASSWORD='#{SECRETS['meta_password']}'")
      expect(out).not_to include('ACCESS_KEY')
      expect(out).not_to include('SECRET_KEY')
    end
  end

  describe 'monit' do
    it 'gives stop longer than the script waits' do
      monit = File.read(File.join(__dir__, '../../jobs/juicefs-mount/monit'))
      expect(monit).to match(/stop program .* with timeout 300 seconds/)
    end
  end
end

require 'spec_helper'
require 'support/link_consumer_examples'
require 'support/lifecycle'

describe 'juicefs-webdav' do
  let(:dav) { { 'juicefs' => { 'webdav' => { 'user' => SECRETS['webdav_user'], 'password' => SECRETS['webdav_password'] } } } }

  it 'consumes the juicefs_mount link under the name the volume driver uses' do
    consumes = YAML.load_file(File.join(__dir__, '../../jobs/juicefs-webdav/spec')).fetch('consumes')
    expect(consumes).to eq([{ 'name' => 'juicefs_volume', 'type' => 'juicefs_mount', 'optional' => true }])
  end

  describe 'bin/run' do
    include_examples 'a link consumer', 'juicefs-webdav', 'bin/run',
                     { 'juicefs' => { 'webdav' => { 'user' => SECRETS['webdav_user'], 'password' => SECRETS['webdav_password'] } } }

    let(:template) { release.job('juicefs-webdav').template('bin/run') }

    it 'passes the flags that every process needs and leaves the background jobs to the mount' do
      out = template.render(dav, consumes: juicefs_link, spec: instance_spec)
      expect(out).to include('--no-agent', '--no-usage-report', "--metrics '127.0.0.1:9568'", '--no-bgjob')
      expect(out).to include("'0.0.0.0:9007'")
      expect(out).not_to include('--cert-file')
      expect(out).not_to include('--backup-meta')
    end

    it 'takes the background jobs and the metadata backups when it is told to own them' do
      props = deep_merge(dav, 'juicefs' => { 'webdav' => { 'background_jobs' => true } })
      out = template.render(props, consumes: juicefs_link, spec: instance_spec)
      expect(out).to include('--backup-meta 3600s')
      expect(out).not_to include('--no-bgjob')
    end

    it 'waits for the volume before it execs the server' do
      out = template.render(dav, consumes: juicefs_link, spec: instance_spec)
      expect(out).to include('VOLUME_WAIT_SECS=180')
      expect(out.index('wait_for_volume')).to be < out.index('exec /var/vcap/packages/juicefs/bin/juicefs')
    end

    it 'refuses a negative volume wait' do
      props = deep_merge(dav, 'juicefs' => { 'webdav' => { 'volume_wait_secs' => -1 } })
      expect { template.render(props, consumes: juicefs_link, spec: instance_spec) }.to raise_error(/volume_wait_secs/)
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

    it 'exports the WebDAV credentials, the metadata password, and the passphrase' do
      link = juicefs_link('juicefs' => { 'encryption' => { 'passphrase' => SECRETS['passphrase'] } })
      out = template.render(dav, consumes: link, spec: instance_spec)
      expect(out).to include("export WEBDAV_USER='#{SECRETS['webdav_user']}'")
      expect(out).to include("export WEBDAV_PASSWORD='#{SECRETS['webdav_password']}'")
      expect(out).to include("export META_PASSWORD='#{SECRETS['meta_password']}'")
      expect(out).to include("export JFS_RSA_PASSPHRASE='#{SECRETS['passphrase']}'")
    end

    it 'leaves the object store keys out' do
      out = template.render(dav, consumes: juicefs_link, spec: instance_spec)
      expect(out).not_to include(SECRETS['access_key'])
      expect(out).not_to include(SECRETS['secret_key'])
    end

    it 'points SSL_CERT_FILE at the bundle when the object store has a CA' do
      expect(template.render(dav, consumes: juicefs_link, spec: instance_spec))
        .to include('export SSL_CERT_FILE=/var/vcap/data/juicefs-webdav/ca-bundle.crt')
      no_ca = juicefs_link('juicefs' => { 'storage' => { 'ca_cert' => '' } })
      expect(template.render(dav, consumes: no_ca, spec: instance_spec)).not_to include('SSL_CERT_FILE')
    end

    it 'falls back to plain properties for the metadata password' do
      props = deep_merge(dav, plain('juicefs' => { 'metadata' => { 'password' => 'test-plain-meta-password-placeholder' } }))
      expect(template.render(props, spec: instance_spec)).to include("export META_PASSWORD='test-plain-meta-password-placeholder'")
    end

    it 'refuses an empty metadata password' do
      link = juicefs_link('juicefs' => { 'metadata' => { 'password' => '' } })
      expect { template.render(dav, consumes: link, spec: instance_spec) }.to raise_error(/juicefs.metadata.password is empty/)
    end

    it 'refuses a missing credential unless anonymous access is allowed' do
      expect { template.render({}, consumes: juicefs_link, spec: instance_spec) }.to raise_error(/juicefs.webdav.user/)
      anon = { 'juicefs' => { 'webdav' => { 'allow_anonymous' => true } } }
      out = template.render(anon, consumes: juicefs_link, spec: instance_spec)
      expect(out).not_to include('WEBDAV_USER')
    end
  end

  describe 'tls/store-ca.crt' do
    let(:template) { release.job('juicefs-webdav').template('tls/store-ca.crt') }

    it 'renders the object store CA from the link, or from its own property without one' do
      expect(template.render(dav, consumes: juicefs_link, spec: instance_spec)).to eq(FAKE_CA)
      other = "-----BEGIN CERTIFICATE-----\nMIIBother\n-----END CERTIFICATE-----\n"
      props = deep_merge(dav, plain('juicefs' => { 'storage' => { 'ca_cert' => other } }))
      expect(template.render(props, spec: instance_spec)).to eq(other)
    end
  end

  describe 'bin/pre-start' do
    let(:template) { release.job('juicefs-webdav').template('bin/pre-start') }

    it 'builds the CA bundle from the stemcell roots and the object store CA' do
      out = template.render(dav, consumes: juicefs_link, spec: instance_spec)
      expect(out).to include('/etc/ssl/certs/ca-certificates.crt', 'tls/store-ca.crt', 'ca-bundle.crt')
      no_ca = juicefs_link('juicefs' => { 'storage' => { 'ca_cert' => '' } })
      expect(template.render(dav, consumes: no_ca, spec: instance_spec)).not_to include('ca-bundle.crt')
    end

    it 'installs the TLS pair for the server only when one is set' do
      props = deep_merge(dav, 'juicefs' => { 'webdav' => { 'tls' => { 'certificate' => FAKE_CERT, 'key' => FAKE_KEY } } })
      expect(template.render(props, consumes: juicefs_link, spec: instance_spec)).to include('server.crt', 'server.key')
      expect(template.render(dav, consumes: juicefs_link, spec: instance_spec)).not_to include('server.crt')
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

  describe 'tls/key.pem' do
    let(:template) { release.job('juicefs-webdav').template('tls/key.pem') }

    it 'ends with exactly one newline' do
      props = deep_merge(dav, 'juicefs' => { 'webdav' => { 'tls' => { 'certificate' => FAKE_CERT, 'key' => FAKE_KEY } } })
      expect(template.render(props, consumes: juicefs_link, spec: instance_spec)).to eq(FAKE_KEY)
    end
  end

  describe 'lifecycle scripts' do
    include_context 'with lifecycle scripts'

    def render_webdav_scripts(props = dav, consumes: juicefs_link)
      %w[config/env.sh bin/post-start bin/run].each do |name|
        render('juicefs-webdav', name, props, name, consumes: consumes)
      end
    end

    describe 'bin/run' do
      it 'waits until the volume is formatted and then starts the server' do
        volume_appears_on_status_call(3)
        render_webdav_scripts
        _out, err, status = run(File.join(@dir, 'job', 'bin', 'run'))
        expect(status.exitstatus).to eq(0), err
        expect(juicefs_calls.map { |c| c.split.take(2).last }).to eq(%w[status status status webdav])
        expect(juicefs_calls.first).to eq('--no-agent status postgres://juicefs:@10.0.0.9:5432/juicefs?sslmode=disable')
      end

      it 'fails without starting the server when the volume never appears' do
        volume_appears_on_status_call(1_000)
        props = deep_merge(dav, 'juicefs' => { 'webdav' => { 'volume_wait_secs' => 0 } })
        render_webdav_scripts(props)
        _out, err, status = run(File.join(@dir, 'job', 'bin', 'run'))
        expect(status.exitstatus).to eq(1)
        expect(err).to include('test-volume', 'did not appear within 0 seconds')
        expect(juicefs_calls.map { |c| c.split.take(2).last }).to eq(%w[status])
      end

      it 'hands the secrets to the server through the environment and prints none' do
        link = juicefs_link('juicefs' => { 'encryption' => { 'passphrase' => SECRETS['passphrase'] } })
        volume_appears_on_status_call(2)
        render_webdav_scripts(consumes: link)
        out, err, _status = run(File.join(@dir, 'job', 'bin', 'run'))
        expect(juicefs_environments.last).to start_with([SECRETS['meta_password'], SECRETS['passphrase']].join('|'))
        juicefs_calls.each { |c| SECRETS.each_value { |v| expect(c).not_to include(v) } }
        SECRETS.each_value { |v| expect(out + err).not_to include(v) }
      end
    end

    describe 'bin/post-start' do
      it 'treats a 401 as a server that is up' do
        respond('*/' => [[0, ''], [401, '']])
        render_webdav_scripts
        out, err, status = run(File.join(@dir, 'job', 'bin', 'post-start'))
        expect(status.exitstatus).to eq(0), err
        expect(out).to include('answered 401')
      end

      it 'fails the start when the server never answers' do
        respond('*/' => [[0, '']])
        props = deep_merge(dav, 'juicefs' => { 'webdav' => { 'post_start' => { 'timeout_secs' => 0 } } })
        render_webdav_scripts(props)
        _out, _err, status = run(File.join(@dir, 'job', 'bin', 'post-start'))
        expect(status.exitstatus).to eq(1)
      end
    end
  end
end

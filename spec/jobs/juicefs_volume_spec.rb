require 'spec_helper'

describe 'juicefs-volume' do
  let(:job) { release.job('juicefs-volume') }
  let(:props) do
    { 'juicefs' => { 'volume_name' => 'test-volume',
                     'meta_url' => 'postgres://juicefs@10.0.0.9:5432/juicefs',
                     'meta_password' => SECRETS['meta_password'],
                     'bucket' => 'https://10.0.0.10:9000/juicefs',
                     'access_key' => SECRETS['access_key'],
                     'secret_key' => SECRETS['secret_key'] } }
  end

  describe 'bin/pre-start' do
    let(:template) { job.template('bin/pre-start') }

    it 'formats without updating and then applies the config' do
      out = template.render(props)
      expect(out).to include('format --no-update')
      expect(out).to include('--no-agent config')
      expect(out).to include("VOLUME='test-volume'")
    end

    it 'puts no secret on any command line' do
      out = command_text(template.render(props))
      SECRETS.each_value { |v| expect(out).not_to include(v) }
    end

    it 'refuses a metadata URL that carries a password' do
      bad = deep_merge(props, 'juicefs' => { 'meta_url' => 'mysql://juicefs:hunter2@10.0.0.9:3306/juicefs' })
      expect { template.render(bad) }.to raise_error(/contains a password/)
    end

    it 'refuses a PostgreSQL URL with no user' do
      bad = deep_merge(props, 'juicefs' => { 'meta_url' => 'postgres://10.0.0.9:5432/juicefs' })
      expect { template.render(bad) }.to raise_error(/user name/)
    end

    it 'refuses an invalid volume name' do
      bad = deep_merge(props, 'juicefs' => { 'volume_name' => 'Bad_Name' })
      expect { template.render(bad) }.to raise_error(/not a valid volume name/)
    end

    %w[volume_name meta_url bucket].each do |key|
      it "refuses a missing juicefs.#{key}" do
        bad = props.dup
        bad['juicefs'] = props['juicefs'].reject { |k, _| k == key }
        expect { template.render(bad) }.to raise_error(/#{key}/)
      end
    end

    it 'refuses an unknown compression algorithm' do
      bad = deep_merge(props, 'juicefs' => { 'compress' => 'gzip' })
      expect { template.render(bad) }.to raise_error(/compress/)
    end

    it 'passes the RSA key by file when encryption is on' do
      enc = deep_merge(props, 'juicefs' => { 'encryption' => { 'rsa_key' => FAKE_KEY, 'passphrase' => SECRETS['passphrase'] } })
      out = template.render(enc)
      expect(out).to include('--encrypt-rsa-key "${JOB_DIR}/config/encrypt-rsa.pem"')
      expect(command_text(out)).not_to include(SECRETS['passphrase'])
    end

    it 'builds a CA bundle only when a CA is set' do
      expect(template.render(props)).not_to include('ca-bundle.crt')
      with_ca = deep_merge(props, 'juicefs' => { 'ca' => FAKE_CA })
      expect(template.render(with_ca)).to include('ca-bundle.crt')
    end
  end

  describe 'config/env.sh' do
    let(:template) { job.template('config/env.sh') }

    it 'exports the secrets by their variable names' do
      enc = deep_merge(props, 'juicefs' => { 'encryption' => { 'passphrase' => SECRETS['passphrase'] } })
      out = template.render(enc)
      expect(out).to include("export META_PASSWORD='#{SECRETS['meta_password']}'")
      expect(out).to include("export ACCESS_KEY='#{SECRETS['access_key']}'")
      expect(out).to include("export SECRET_KEY='#{SECRETS['secret_key']}'")
      expect(out).to include("export JFS_RSA_PASSPHRASE='#{SECRETS['passphrase']}'")
    end

    it 'also exports REDIS_PASSWORD for a Redis metadata URL' do
      redis = deep_merge(props, 'juicefs' => { 'meta_url' => 'redis://10.0.0.9:6379/1' })
      expect(template.render(redis)).to include('export REDIS_PASSWORD=')
    end

    it 'skips empty keys' do
      none = deep_merge(props, 'juicefs' => { 'access_key' => '', 'secret_key' => '' })
      out = template.render(none)
      expect(out).not_to include('ACCESS_KEY')
      expect(out).not_to include('SECRET_KEY')
    end

    it 'quotes a value that holds a single quote' do
      odd = deep_merge(props, 'juicefs' => { 'secret_key' => "it's" })
      expect(template.render(odd)).to include(%q(export SECRET_KEY='it'\''s'))
    end
  end

  describe 'link' do
    it 'provides the volume name, metadata URL, and metadata password' do
      provides = YAML.load_file(File.join(__dir__, '../../jobs/juicefs-volume/spec'))['provides']
      link = provides.find { |l| l['name'] == 'juicefs' }
      expect(link['type']).to eq('juicefs')
      expect(link['properties']).to include('juicefs.volume_name', 'juicefs.meta_url', 'juicefs.meta_password')
    end
  end
end

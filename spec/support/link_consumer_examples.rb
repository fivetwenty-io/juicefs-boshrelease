# The gateway and WebDAV jobs share one rule for finding the volume, so each
# job runs the same checks against its own bin/run.
#
# extra_props holds the properties the job needs besides the volume, which
# are its credentials.
shared_examples 'a link consumer' do |job_name, script, extra_props|
  let(:job) { release.job(job_name) }
  let(:template) { job.template(script) }

  def merged(props)
    deep_merge(props, extra_props_for_example)
  end

  let(:extra_props_for_example) { extra_props }

  it 'builds the PostgreSQL metadata URL from the link, with no password' do
    out = template.render(merged({}), consumes: juicefs_link, spec: instance_spec)
    expect(out).to include("'postgres://juicefs:@10.0.0.9:5432/juicefs?sslmode=disable'")
  end

  it 'builds the MySQL metadata URL the way the launcher does' do
    mysql = { 'juicefs' => { 'metadata' => { 'type' => 'mysql', 'port' => 3306, 'options' => 'tls=skip-verify' } } }
    out = template.render(merged({}), consumes: juicefs_link(mysql), spec: instance_spec)
    expect(out).to include("'mysql://juicefs:@(10.0.0.9:3306)/juicefs?tls=skip-verify'")
  end

  it 'takes the default port of the engine when the port is unset' do
    link = juicefs_link('juicefs' => { 'metadata' => { 'port' => 0, 'options' => '' } })
    out = template.render(merged({}), consumes: link, spec: instance_spec)
    expect(out).to include("'postgres://juicefs:@10.0.0.9:5432/juicefs'")
    mysql = juicefs_link('juicefs' => { 'metadata' => { 'type' => 'mysql', 'port' => 0, 'options' => '' } })
    out = template.render(merged({}), consumes: mysql, spec: instance_spec)
    expect(out).to include("'mysql://juicefs:@(10.0.0.9:3306)/juicefs'")
  end

  it 'brackets an IPv6 metadata host and escapes the user name' do
    meta = { 'juicefs' => { 'metadata' => { 'host' => 'fd00::9', 'user' => 'ju ice@fs' } } }
    out = template.render(merged({}), consumes: juicefs_link(meta), spec: instance_spec)
    expect(out).to include("'postgres://ju%20ice%40fs:@[fd00::9]:5432/juicefs?sslmode=disable'")
  end

  it 'falls back to its own plain properties without a link' do
    out = template.render(merged(plain('juicefs' => { 'metadata' => { 'host' => '10.0.0.77', 'database' => 'other' } })),
                          spec: instance_spec)
    expect(out).to include("'postgres://juicefs:@10.0.0.77:5432/other?sslmode=disable'")
  end

  it 'prefers the link over the plain properties' do
    props = merged(plain('juicefs' => { 'metadata' => { 'host' => '10.0.0.77' } }))
    out = template.render(props, consumes: juicefs_link, spec: instance_spec)
    expect(out).to include('10.0.0.9')
    expect(out).not_to include('10.0.0.77')
  end

  it 'refuses to render with neither a link nor properties' do
    expect { template.render(merged({}), spec: instance_spec) }.to raise_error(/juicefs.volume.name is not set/)
  end

  it 'refuses to render with a name and no metadata' do
    props = merged('juicefs' => { 'volume' => { 'name' => 'test-volume' } })
    expect { template.render(props, spec: instance_spec) }.to raise_error(/juicefs.metadata is not set/)
  end

  it 'refuses a metadata engine that upstream does not support' do
    props = merged(plain('juicefs' => { 'metadata' => { 'type' => 'redis' } }))
    expect { template.render(props, spec: instance_spec) }.to raise_error(/postgres or mysql/)
  end

  it 'refuses metadata options that carry a password' do
    props = merged(plain('juicefs' => { 'metadata' => { 'options' => 'sslmode=disable&password=hunter2' } }))
    expect { template.render(props, spec: instance_spec) }.to raise_error(/juicefs.metadata.options contains a password/)
  end

  it 'refuses a metadata block without a host, user, or database' do
    %w[host user database].each do |key|
      props = merged(plain('juicefs' => { 'metadata' => { key => '' } }))
      expect { template.render(props, spec: instance_spec) }.to raise_error(/juicefs.metadata.#{key} is required/)
    end
  end

  it 'refuses an invalid volume name' do
    props = merged(plain('juicefs' => { 'volume' => { 'name' => 'x' } }))
    expect { template.render(props, spec: instance_spec) }.to raise_error(/not a valid volume name/)
  end

  it 'puts no secret on any command line' do
    link = juicefs_link('juicefs' => { 'encryption' => { 'passphrase' => SECRETS['passphrase'] } })
    out = command_text(template.render(merged({}), consumes: link, spec: instance_spec))
    SECRETS.each_value { |v| expect(out).not_to include(v) }
  end
end

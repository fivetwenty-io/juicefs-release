require 'erb'
require 'json'
require 'yaml'
require 'ostruct'
require 'minitest/autorun'

ROOT = File.expand_path('..', __dir__)

class RenderContext
  attr_reader :spec

  def initialize(job, properties = {}, links = {}, bootstrap = true)
    job_spec = YAML.load_file(File.join(ROOT, 'jobs', job, 'spec'))
    @properties = job_spec.fetch('properties', {}).transform_values { |value| value['default'] }.merge(properties)
    @links = links
    @spec = OpenStruct.new(id: 'local-vm', bootstrap: bootstrap)
  end

  def p(name)
    @properties.fetch(name)
  end

  def link(name)
    @links.fetch(name)
  end

  def if_link(name)
    yield @links[name] if @links.key?(name)
  end

  def render(job, template)
    ERB.new(File.read(File.join(ROOT, 'jobs', job, 'templates', template))).result(binding)
  end

  # BOSH renders the monit file with the same ERB context as job templates.
  def render_monit(job)
    ERB.new(File.read(File.join(ROOT, 'jobs', job, 'monit'))).result(binding)
  end
end

class CloudControllerLinkTemplatesTest < Minitest::Test
  def test_registration_uses_public_api_route_and_preserves_tls_ca_json_escaping
    properties = {
      'juicefs.cf.password' => "secret\"with\nnewlines",
      'juicefs.cf.system_domain' => 'system.example.com',
      'juicefs.cf.additional_ca_certificates' => ['router-root'],
      'juicefs.acceptance.apps_domain' => 'apps.example.com'
    }
    broker = FakeLink.new({'juicefs.broker.port' => 8080, 'juicefs.broker.username' => 'broker', 'juicefs.broker.password' => 'secret'})
    links = {'juicefs_broker' => broker}

    %w[register-broker deregister-broker].each do |job|
      config = JSON.parse(RenderContext.new(job, properties, links).render(job, 'config.json.erb'))
      assert_equal 'https://api.system.example.com', config['apiURL']
      assert_equal 'router-root', config['caCert']
      assert_equal properties['juicefs.cf.password'], config['cfPassword']
    end

    links.delete('juicefs_broker')
    acceptance = JSON.parse(RenderContext.new('juicefs-acceptance-tests', properties, links).render('juicefs-acceptance-tests', 'config.json.erb'))
    assert_equal 'https://api.system.example.com', acceptance['apiURL']
    assert_equal 'router-root', acceptance['caCert']
    assert_equal properties['juicefs.acceptance.apps_domain'], acceptance['appsDomain']
  end
end

class FakeLink
  attr_reader :instances

  def initialize(properties, id = 'local-vm')
    @properties = properties
    @instances = [OpenStruct.new(id: id)]
  end

  def p(name)
    @properties.fetch(name)
  end
end

class VolumeLifecycleTemplatesTest < Minitest::Test
  def render(template, properties = {})
    RenderContext.new('juicefs-volume', properties).render('juicefs-volume', template)
  end

  def assert_valid_bash(script)
    IO.popen(['bash', '-n'], 'r+', err: [:child, :out]) do |io|
      io.write(script)
      io.close_write
      assert_equal '', io.read
    end
    assert $?.success?, 'rendered script is not valid bash'
  end

  def test_stop_waits_for_the_client_before_detaching_and_killing_it
    ctl = render('ctl.erb')
    assert_valid_bash(ctl)
    assert_includes ctl, 'STOP_TIMEOUT=120'
    assert_includes ctl, "MOUNT_POINT='/var/vcap/data/juicefs-volume/mount'"
    stop = ctl[ctl.index('  stop)')..]
    term = stop.index('kill -TERM')
    wait = stop.index('STOP_TIMEOUT', term)
    detach = stop.index('umount -l', wait)
    kill = stop.index('kill -KILL', detach)
    assert term && wait && detach && kill, 'stop must TERM, wait, detach the mount, then KILL'
  end

  def test_start_clears_a_stale_mount_before_creating_the_mount_point
    ctl = render('ctl.erb')
    assert_valid_bash(ctl)
    start = ctl[ctl.index('  start)')..]
    clear = start.index('clear_stale_mount')
    create = start.index('install -d -m 0755 "$MOUNT_POINT"')
    assert clear && create && clear < create, 'start must clear a stale mount before creating the mount point'
    assert_includes ctl, 'umount -l "$MOUNT_POINT"'
    pre_start = render('pre-start.erb')
    assert_valid_bash(pre_start)
    refute_includes pre_start, '/var/vcap/data/juicefs-volume/mount', 'pre-start runs before stale mount cleanup'
  end

  def test_monit_stop_timeout_covers_the_ctl_stop_timeout
    assert_includes RenderContext.new('juicefs-volume').render_monit('juicefs-volume'),
      'stop program "/var/vcap/jobs/juicefs-volume/bin/ctl stop" with timeout 135 seconds'
    custom = {'juicefs.volume.stop_timeout' => 200}
    assert_includes render('ctl.erb', custom), 'STOP_TIMEOUT=200'
    assert_includes RenderContext.new('juicefs-volume', custom).render_monit('juicefs-volume'), 'with timeout 215 seconds'
  end

  def test_stop_timeout_must_outlast_the_client_grace_period_and_fit_the_agent_stop_window
    [30, 241, '120', nil].each do |value|
      assert_raises(RuntimeError) { render('ctl.erb', 'juicefs.volume.stop_timeout' => value) }
    end
    assert_includes render('ctl.erb', 'juicefs.volume.stop_timeout' => 240), 'STOP_TIMEOUT=240'
  end

  def test_mount_point_is_shell_quoted
    ctl = render('ctl.erb', 'juicefs.volume.mount_point' => "/var/vcap/data/it's here")
    assert_valid_bash(ctl)
    assert_includes ctl, %q(MOUNT_POINT='/var/vcap/data/it'\''s here')
  end
end

class AzureTemplatesTest < Minitest::Test
  def setup
    @metadata = {'type' => 'postgres', 'host' => 'server.postgres.database.azure.com', 'database' => 'juicefs', 'user' => 'identity', 'password' => ''}
    @storage = {'type' => 'wasb', 'bucket' => 'https://container.blob.core.windows.net', 'access_key' => 'account', 'managed_identity' => true, 'managed_identity_client_id' => 'blob-client-id'}
    @proxy = FakeLink.new({'azure_postgres_auth_proxy.port' => 15432})
    @volume = FakeLink.new({'juicefs.metadata' => @metadata, 'juicefs.storage' => @storage, 'juicefs.volume.name' => 'volume'})
  end

  def test_mounter_and_driver_use_local_proxy_and_preserve_blob_identity
    ['juicefs-volume', 'juicefs-volume-driver'].each do |job|
      props = job == 'juicefs-volume' ? {'juicefs.metadata' => @metadata, 'juicefs.storage' => @storage} : {}
      links = {'azure_postgres_proxy' => @proxy}
      links['juicefs_volume'] = @volume if job == 'juicefs-volume-driver'
      rendered = RenderContext.new(job, props, links).render(job, 'config.json.erb')
      cfg = JSON.parse(rendered)
      assert_equal '127.0.0.1', cfg['metadata']['host']
      assert_equal 15432, cfg['metadata']['port']
      assert_equal 'sslmode=disable', cfg['metadata']['options']
      assert_equal 'identity', cfg['metadata']['user']
      assert_equal true, cfg['storage']['managed_identity']
      assert_equal 'blob-client-id', cfg['storage']['managed_identity_client_id']
    end
    assert_equal 'server.postgres.database.azure.com', @metadata['host']
  end

  def test_proxy_link_requires_colocation_and_passwordless_postgres
    props = {'juicefs.metadata' => @metadata, 'juicefs.storage' => @storage}
    remote = FakeLink.new({'azure_postgres_auth_proxy.port' => 5432}, 'remote-vm')
    assert_raises(RuntimeError) { RenderContext.new('juicefs-volume', props, {'azure_postgres_proxy' => remote}).render('juicefs-volume', 'config.json.erb') }
    @metadata['password'] = 'secret'
    assert_raises(RuntimeError) { RenderContext.new('juicefs-volume', props, {'azure_postgres_proxy' => @proxy}).render('juicefs-volume', 'config.json.erb') }
    @metadata['password'] = ''
    @metadata['type'] = 'mysql'
    assert_raises(RuntimeError) { RenderContext.new('juicefs-volume', props, {'azure_postgres_proxy' => @proxy}).render('juicefs-volume', 'config.json.erb') }
  end

  def test_existing_backends_without_proxy_are_preserved
    cfg = JSON.parse(RenderContext.new('juicefs-volume-driver', {}, {'juicefs_volume' => @volume}).render('juicefs-volume-driver', 'config.json.erb'))
    assert_equal @metadata, cfg['metadata']
  end

  def test_proxy_bpm_locks_listener_credentials_and_verified_tls
    props = {'azure_postgres_auth_proxy.host' => 'server.postgres.database.azure.com'}
    render = ->(extra) { YAML.safe_load(RenderContext.new('azure-postgres-auth-proxy', props.merge(extra)).render('azure-postgres-auth-proxy', 'bpm.yml.erb'))['processes'].first }
    process = render.call({})
    assert_includes process['args'], '-listen-addr=127.0.0.1:5432'
    assert_equal 'ManagedIdentityCredential', process['env']['AZURE_TOKEN_CREDENTIALS']
    assert_equal 'system', process['env']['PGSSLROOTCERT']
    assert_equal '/var/vcap/packages/ca-certificates/certs/ca-certificates.crt', process['env']['SSL_CERT_FILE']
    refute process['env'].key?('AZURE_CLIENT_ID')
    custom = render.call({'azure_postgres_auth_proxy.client_id' => 'pg-client-id', 'azure_postgres_auth_proxy.ca_cert' => 'pem'})
    assert_equal 'pg-client-id', custom['env']['AZURE_CLIENT_ID']
    assert_equal '/var/vcap/jobs/azure-postgres-auth-proxy/config/ca.crt', custom['env']['SSL_CERT_FILE']
    assert_raises(RuntimeError) { render.call({'azure_postgres_auth_proxy.port' => 0}) }
    assert_raises(RuntimeError) { render.call({'azure_postgres_auth_proxy.host' => '127.0.0.1'}) }
  end

  def test_initialization_only_runs_in_bootstrap_launcher
    props = {'juicefs.volume.initialize' => true}
    bootstrap = RenderContext.new('juicefs-volume', props)
    assert_includes bootstrap.render('juicefs-volume', 'mount.erb'), 'juicefs-launcher format'
    refute_includes bootstrap.render('juicefs-volume', 'pre-start.erb'), 'juicefs-launcher format'
    refute_includes RenderContext.new('juicefs-volume', props, {}, false).render('juicefs-volume', 'mount.erb'), 'juicefs-launcher format'
    refute_includes RenderContext.new('juicefs-volume').render('juicefs-volume', 'mount.erb'), 'juicefs-launcher format'
  end
end

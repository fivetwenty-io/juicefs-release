require 'erb'
require 'json'
require 'yaml'
require 'open3'
require 'tmpdir'
require 'fileutils'
require 'ostruct'
require 'minitest/autorun'

ROOT = File.expand_path('..', __dir__)

class RenderContext
  attr_reader :spec

  def initialize(job, properties = {}, links = {}, bootstrap = true)
    job_spec = YAML.load_file(File.join(ROOT, 'jobs', job, 'spec'))
    defaults = job_spec.fetch('properties', {}).transform_values { |value| value['default'] }
    # BOSH treats a nil property as unset and uses the spec default.
    @properties = defaults.merge(properties) { |_name, default, value| value.nil? ? default : value }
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
    [30, 241, '120'].each do |value|
      assert_raises(RuntimeError) { render('ctl.erb', 'juicefs.volume.stop_timeout' => value) }
    end
    assert_includes render('ctl.erb', 'juicefs.volume.stop_timeout' => 240), 'STOP_TIMEOUT=240'
    # BOSH treats a nil property as unset, so it takes the spec default.
    assert_includes render('ctl.erb', 'juicefs.volume.stop_timeout' => nil), 'STOP_TIMEOUT=120'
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

  def test_driver_squashes_to_the_broker_directory_owner_by_default
    render = ->(props) { JSON.parse(RenderContext.new('juicefs-volume-driver', props, {'juicefs_volume' => @volume}).render('juicefs-volume-driver', 'config.json.erb'))['volume'] }
    assert_equal '2000:2000', render.call({})['allSquash']
    assert_equal '3000:3001', render.call({'juicefs.driver.all_squash' => '3000:3001'})['allSquash']
    assert_equal '', render.call({'juicefs.driver.all_squash' => ''})['allSquash']
    assert_equal '2147483647:1', render.call({'juicefs.driver.all_squash' => '2147483647:1'})['allSquash']
  end

  def test_driver_rejects_an_all_squash_account_the_metadata_engine_cannot_store
    ['2000', '2000:', ':2000', 'a:b', '-1:2000', '2000:2000:1', '4294967294:4294967294', '2147483648:2000', '2000:2147483648', '0:2000', '2000:0', 2000, true].each do |value|
      assert_raises(RuntimeError, "all_squash #{value.inspect}") do
        RenderContext.new('juicefs-volume-driver', {'juicefs.driver.all_squash' => value}, {'juicefs_volume' => @volume}).render('juicefs-volume-driver', 'config.json.erb')
      end
    end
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

  def mount_script(props = {}, bootstrap = true)
    RenderContext.new('juicefs-volume', props, {}, bootstrap).render('juicefs-volume', 'mount.erb')
  end

  def syntax_ok?(script)
    _out, _err, status = Open3.capture3('bash', '-n', stdin_data: script)
    status.success?
  end

  def test_mount_script_initializes_with_retries_before_it_execs_the_mount
    script = mount_script('juicefs.volume.initialize' => true)
    assert syntax_ok?(script), 'bootstrap mount script is not valid bash'
    format_call = %r{/var/vcap/packages/juicefs-launcher/bin/juicefs-launcher format \\\n\s+/var/vcap/jobs/juicefs-volume/config/config.json}
    mount_call = 'exec /var/vcap/packages/juicefs-launcher/bin/juicefs-launcher mount /var/vcap/jobs/juicefs-volume/config/config.json'
    assert_includes script, 'set -euo pipefail'
    assert_includes script, 'for attempt in {1..60}'
    assert_includes script, 'sleep 5'
    assert_includes script, 'initialize.stderr.log'
    assert_includes script, 'exit 1'
    assert script =~ format_call, 'format call missing'
    assert script.index(mount_call), 'mount exec missing'
    assert_operator script =~ format_call, :<, script.index(mount_call)
    assert_equal 1, script.scan(mount_call).size
  end

  def test_mount_script_only_mounts_when_it_does_not_initialize
    [[{}, true], [{'juicefs.volume.initialize' => true}, false], [{'juicefs.volume.initialize' => false}, true]].each do |props, bootstrap|
      script = mount_script(props, bootstrap)
      assert syntax_ok?(script), "mount script is not valid bash for #{props} bootstrap=#{bootstrap}"
      refute_includes script, 'juicefs-launcher format'
      refute_includes script, 'for attempt'
      assert_includes script, 'exec /var/vcap/packages/juicefs-launcher/bin/juicefs-launcher mount /var/vcap/jobs/juicefs-volume/config/config.json'
    end
  end
end

class VolumeDriverTemplatesTest < Minitest::Test
  def driver_ctl(props = {})
    RenderContext.new('juicefs-volume-driver', props).render('juicefs-volume-driver', 'ctl.erb')
  end

  def test_driver_listens_on_the_default_loopback_port
    ctl = driver_ctl
    assert ctl.start_with?("#!/usr/bin/env bash\n"), 'shebang must be the first line'
    assert_includes ctl, 'export JUICEFS_DRIVER_ADDR="127.0.0.1:7591"'
  end

  def test_driver_listens_on_the_configured_port
    assert_includes driver_ctl('juicefs.driver.listen_port' => 7600), 'export JUICEFS_DRIVER_ADDR="127.0.0.1:7600"'
  end

  def test_driver_rejects_ports_outside_the_tcp_range
    [0, 65536, -1, '7591', 7591.5, '7591"; id; "'].each do |port|
      assert_raises(RuntimeError, "listen_port #{port.inspect}") { driver_ctl('juicefs.driver.listen_port' => port) }
    end
  end
end

class TrashAndCompressionTemplatesTest < Minitest::Test
  METADATA = {'type' => 'postgres', 'host' => 'database.internal', 'database' => 'juicefs', 'user' => 'identity', 'password' => 'secret'}
  STORAGE = {'type' => 's3', 'bucket' => 'https://objects.example.com/juicefs', 'access_key' => 'key', 'secret_key' => 'secret'}

  def render_volume(properties = {})
    props = {'juicefs.metadata' => METADATA, 'juicefs.storage' => STORAGE}.merge(properties)
    JSON.parse(RenderContext.new('juicefs-volume', props).render('juicefs-volume', 'config.json.erb'))['volume']
  end

  def render_format(properties = {})
    database = FakeLink.new({'databases.port' => 5432, 'databases.roles' => [{'name' => 'juicefs', 'password' => 'secret'}]})
    database.instances.first.address = '10.0.0.4'
    blobstore = FakeLink.new({'blobstore.hostname' => 'blobstore.internal', 'blobstore.port' => 4443, 'blobstore.admin_users' => [{'username' => 'juicefs', 'password' => 'secret'}]})
    links = {'postgres' => database, 'blobstore' => blobstore}
    JSON.parse(RenderContext.new('format-volume', properties, links).render('format-volume', 'config.json.erb'))['volume']
  end

  def test_trash_is_off_and_new_filesystems_use_lz4_by_default
    [render_volume, render_format].each do |volume|
      assert_equal 0, volume['trashDays']
      assert_equal 'lz4', volume['compression']
    end
  end

  def test_mounter_and_format_errand_render_configured_settings
    props = {'juicefs.volume.trash_days' => 7, 'juicefs.volume.compression' => 'zstd'}
    [render_volume(props), render_format(props)].each do |volume|
      assert_equal 7, volume['trashDays']
      assert_equal 'zstd', volume['compression']
    end
    assert_equal 36500, render_volume('juicefs.volume.trash_days' => 36500)['trashDays']
    assert_equal 'none', render_format('juicefs.volume.compression' => 'none')['compression']
  end

  def test_rejects_trash_days_and_compression_the_launcher_cannot_pass_to_juicefs
    [-1, 36501, '7', 1.5, true].each do |days|
      assert_raises(RuntimeError, "trash_days #{days.inspect}") { render_volume('juicefs.volume.trash_days' => days) }
      assert_raises(RuntimeError, "trash_days #{days.inspect}") { render_format('juicefs.volume.trash_days' => days) }
    end
    ['gzip', 'LZ4', '', 4].each do |compression|
      assert_raises(RuntimeError, "compression #{compression.inspect}") { render_volume('juicefs.volume.compression' => compression) }
      assert_raises(RuntimeError, "compression #{compression.inspect}") { render_format('juicefs.volume.compression' => compression) }
    end
  end
end

class BackgroundJobsTemplatesTest < Minitest::Test
  METADATA = {'type' => 'postgres', 'host' => 'database.internal', 'database' => 'juicefs', 'user' => 'identity', 'password' => 'secret'}
  STORAGE = {'type' => 's3', 'bucket' => 'https://objects.example.com/juicefs', 'access_key' => 'key', 'secret_key' => 'secret'}

  def render_mounter(properties = {})
    props = {'juicefs.metadata' => METADATA, 'juicefs.storage' => STORAGE}.merge(properties)
    JSON.parse(RenderContext.new('juicefs-volume', props).render('juicefs-volume', 'config.json.erb'))['volume']
  end

  def render_driver(properties = {})
    volume = FakeLink.new({'juicefs.metadata' => METADATA, 'juicefs.storage' => STORAGE, 'juicefs.volume.name' => 'volume'})
    JSON.parse(RenderContext.new('juicefs-volume-driver', properties, {'juicefs_volume' => volume}).render('juicefs-volume-driver', 'config.json.erb'))['volume']
  end

  def test_the_broker_mount_owns_background_jobs_and_cell_mounts_do_not
    assert_equal false, render_mounter['noBGJob']
    assert_equal true, render_driver['noBGJob']
  end

  def test_each_mount_can_be_switched
    assert_equal true, render_mounter('juicefs.volume.background_jobs' => false)['noBGJob']
    assert_equal false, render_driver('juicefs.driver.background_jobs' => true)['noBGJob']
  end

  def test_nil_properties_fall_back_to_the_spec_defaults_like_bosh
    volume = render_mounter('juicefs.volume.trash_days' => nil, 'juicefs.volume.compression' => nil, 'juicefs.volume.background_jobs' => nil)
    assert_equal 0, volume['trashDays']
    assert_equal 'lz4', volume['compression']
    assert_equal false, volume['noBGJob']
    assert_equal true, render_driver('juicefs.driver.background_jobs' => nil)['noBGJob']
  end

  def test_rejects_values_that_are_not_booleans
    ['true', 'false', 1, 0, ''].each do |value|
      assert_raises(RuntimeError, "volume #{value.inspect}") { render_mounter('juicefs.volume.background_jobs' => value) }
      assert_raises(RuntimeError, "driver #{value.inspect}") { render_driver('juicefs.driver.background_jobs' => value) }
    end
  end
end

class BrokerControlScriptTest < Minitest::Test
  # Renders ctl for the broker and runs it against stand-ins for findmnt, setsid,
  # and the broker binary, with every path redirected into a temporary directory.
  def sandbox(dir, mount_point:, timeout: nil, mounted: true)
    props = {'juicefs.broker.password' => 'pw'}
    props['juicefs.broker.mount_ready_timeout'] = timeout if timeout
    link = FakeLink.new({'juicefs.volume.mount_point' => mount_point})
    ctl = RenderContext.new('juicefs-broker', props, {'juicefs_mount' => link}).render('juicefs-broker', 'ctl.erb')
    ctl = ctl.gsub('/var/vcap/sys/run', "#{dir}/run").gsub('/var/vcap/sys/log', "#{dir}/log").gsub('/var/vcap/packages/cf-volume-broker/bin', "#{dir}/bin")
    FileUtils.mkdir_p(["#{dir}/bin", "#{dir}/stubs"])
    File.write("#{dir}/bin/cf-volume-broker", "#!/bin/sh\nexec sleep 30\n")
    File.write("#{dir}/stubs/findmnt", "#!/bin/sh\necho \"$*\" >> #{dir}/findmnt.calls\n#{mounted ? 'echo fuse.juicefs' : 'exit 0'}\n")
    File.write("#{dir}/stubs/setsid", "#!/bin/sh\nexec \"$@\"\n")
    File.write("#{dir}/ctl", ctl)
    FileUtils.chmod(0o755, ["#{dir}/bin/cf-volume-broker", "#{dir}/stubs/findmnt", "#{dir}/stubs/setsid", "#{dir}/ctl"])
    {'PATH' => "#{dir}/stubs:#{ENV['PATH']}"}
  end

  def wait_until(seconds = 10)
    deadline = Time.now + seconds
    sleep 0.1 until yield || Time.now > deadline
    assert yield
  end

  def alive?(pid)
    system('kill', '-0', pid, err: File::NULL)
  end

  def test_rendered_script_is_valid_bash
    Dir.mktmpdir do |dir|
      sandbox(dir, mount_point: '/mnt/juicefs')
      _out, err, status = Open3.capture3('bash', '-n', "#{dir}/ctl")
      assert status.success?, err
    end
  end

  def test_start_returns_at_once_and_the_pidfile_holds_the_broker
    Dir.mktmpdir do |dir|
      env = sandbox(dir, mount_point: '/mnt/juicefs')
      started = Time.now
      _out, err, status = Open3.capture3(env, "#{dir}/ctl", 'start')
      assert status.success?, err
      assert_operator Time.now - started, :<, 3
      pidfile = "#{dir}/run/juicefs-broker/juicefs-broker.pid"
      wait_until { File.exist?(pidfile) && File.read(pidfile).strip =~ /\A\d+\z/ }
      pid = File.read(pidfile).strip
      assert alive?(pid), 'the pidfile pid is not running'
      wait_until { File.exist?("/proc/#{pid}/cmdline") ? File.read("/proc/#{pid}/cmdline").include?('sleep') : true }
      _out, err, stopped = Open3.capture3(env, "#{dir}/ctl", 'stop')
      assert stopped.success?, err
      wait_until { !alive?(pid) }
    end
  end

  def test_start_returns_at_once_when_the_mount_is_missing_and_the_broker_gives_up
    Dir.mktmpdir do |dir|
      env = sandbox(dir, mount_point: '/mnt/juicefs', timeout: 1, mounted: false)
      started = Time.now
      _out, err, status = Open3.capture3(env, "#{dir}/ctl", 'start')
      assert status.success?, err
      assert_operator Time.now - started, :<, 3
      log = "#{dir}/log/juicefs-broker/broker.stderr.log"
      wait_until { File.exist?(log) && File.read(log).include?('JuiceFS root is not mounted') }
      wait_until { !File.exist?("#{dir}/run/juicefs-broker/juicefs-broker.pid") }
    end
  end

  def test_wait_lasts_for_the_configured_timeout
    Dir.mktmpdir do |dir|
      env = sandbox(dir, mount_point: '/mnt/juicefs', timeout: 1, mounted: false)
      Open3.capture3(env, "#{dir}/ctl", 'start')
      wait_until { !File.exist?("#{dir}/run/juicefs-broker/juicefs-broker.pid") }
      # One check per tenth of a second for the timeout, then a final check.
      assert_equal 11, File.read("#{dir}/findmnt.calls").lines.size
    end
  end

  def test_mount_point_reaches_findmnt_unchanged
    Dir.mktmpdir do |dir|
      mount_point = "#{dir}/mount point$x\"'`id`"
      env = sandbox(dir, mount_point: mount_point)
      _out, err, status = Open3.capture3(env, "#{dir}/ctl", 'start')
      assert status.success?, err
      wait_until { File.exist?("#{dir}/findmnt.calls") }
      assert_equal "-rn -o FSTYPE --target #{mount_point}\n", File.read("#{dir}/findmnt.calls").lines.first
      Open3.capture3(env, "#{dir}/ctl", 'stop')
    end
  end

  def test_ctl_does_not_accept_other_commands
    Dir.mktmpdir do |dir|
      env = sandbox(dir, mount_point: '/mnt/juicefs')
      _out, err, status = Open3.capture3(env, "#{dir}/ctl", 'restart')
      assert_equal 2, status.exitstatus
      assert_includes err, 'Usage: ctl {start|stop}'
    end
  end
end

class MountDnsWaitTest < Minitest::Test
  POSTGRES = {'type' => 'postgres', 'host' => 'sql-db.service.cf.internal', 'database' => 'juicefs', 'user' => 'identity', 'password' => 'secret'}

  def render(properties = {}, links = {}, bootstrap = true)
    props = {'juicefs.volume.initialize' => true, 'juicefs.metadata' => POSTGRES}.merge(properties)
    RenderContext.new('juicefs-volume', props, links, bootstrap).render('juicefs-volume', 'mount.erb')
  end

  def valid_bash?(script)
    _out, _err, status = Open3.capture3('bash', '-n', stdin_data: script)
    status.success?
  end

  # Runs the script with every path redirected into dir. getent resolves the
  # host on the call numbered resolves_on, or never when that is nil.
  def run_script(script, dir, resolves_on: nil)
    bin = "#{dir}/bin"
    FileUtils.mkdir_p(["#{bin}", "#{dir}/log"])
    File.write("#{bin}/getent", "#!/bin/bash\nprintf '%s\\n' \"$2\" >> #{dir}/getent.args\n#{resolves_on ? "[ $(wc -l < #{dir}/getent.args) -ge #{resolves_on} ]" : 'false'}\n")
    File.write("#{bin}/sleep", "#!/bin/bash\nexit 0\n")
    File.write("#{bin}/install", "#!/bin/bash\nexit 0\n")
    File.write("#{bin}/juicefs-launcher", "#!/bin/bash\necho \"$1\" >> #{dir}/launcher.calls\nexit 0\n")
    FileUtils.chmod(0o755, Dir["#{bin}/*"])
    path = script.gsub('/var/vcap/sys/log/juicefs-volume', "#{dir}/log").gsub('/var/vcap/packages/juicefs-launcher/bin/juicefs-launcher', "#{bin}/juicefs-launcher")
    File.write("#{dir}/run.sh", path)
    _out, err, status = Open3.capture3({'PATH' => "#{bin}:#{ENV['PATH']}"}, 'bash', "#{dir}/run.sh")
    assert status.success?, err
  end

  def read(dir, name)
    File.exist?("#{dir}/#{name}") ? File.read("#{dir}/#{name}") : ''
  end

  def test_waits_for_the_metadata_host_to_resolve_before_the_first_format
    script = render
    assert valid_bash?(script)
    assert_includes script, 'getent hosts "$META_HOST"'
    assert_operator script.index('getent hosts'), :<, script.index('juicefs-launcher format')
    Dir.mktmpdir do |dir|
      run_script(script, dir, resolves_on: 3)
      assert_equal ['sql-db.service.cf.internal'] * 3, read(dir, 'getent.args').split("\n")
      assert_equal %w[format mount], read(dir, 'launcher.calls').split
      refute_includes read(dir, 'log/initialize.stderr.log'), 'trying format anyway'
    end
  end

  def test_formats_anyway_when_the_host_never_resolves
    Dir.mktmpdir do |dir|
      run_script(render, dir)
      assert_equal 30, read(dir, 'getent.args').split("\n").size
      assert_equal %w[format mount], read(dir, 'launcher.calls').split
      assert_includes read(dir, 'log/initialize.stderr.log'), 'sql-db.service.cf.internal did not resolve within 60 seconds; trying format anyway'
    end
  end

  def test_quotes_the_metadata_host
    host = 'a"b$(id)`x`.example'
    script = render('juicefs.metadata' => POSTGRES.merge('host' => host))
    assert valid_bash?(script)
    assert_includes script, "META_HOST=#{Shellwords.escape(host)}\n"
    refute_includes script, "getent hosts #{host}"
    Dir.mktmpdir do |dir|
      run_script(script, dir)
      assert_equal [host], read(dir, 'getent.args').split("\n").uniq
    end
  end

  def test_reads_the_host_from_the_linked_mounter_on_a_consumer
    link = FakeLink.new({'juicefs.metadata' => POSTGRES.merge('host' => 'linked.example')})
    assert_includes render({'juicefs.metadata' => {}}, {'juicefs_volume' => link}), "META_HOST=linked.example\n"
  end

  def test_skips_the_wait_when_there_is_no_name_to_resolve
    {
      'IPv4 literal' => render('juicefs.metadata' => POSTGRES.merge('host' => '10.0.0.5')),
      'IPv6 literal' => render('juicefs.metadata' => POSTGRES.merge('host' => 'fd00::5')),
      'no host' => render('juicefs.metadata' => {'type' => 'postgres'}),
      'local Azure proxy' => render({}, {'azure_postgres_proxy' => FakeLink.new({'azure_postgres_auth_proxy.port' => 15432})}),
      'not the bootstrap instance' => render({}, {}, false),
      'initialization off' => render('juicefs.volume.initialize' => false)
    }.each do |name, script|
      assert valid_bash?(script), name
      refute_includes script, 'getent', name
    end
  end
end

class BrokerStartTimeoutTest < Minitest::Test
  def test_monit_allows_the_start_program_ninety_seconds
    monit = File.read(File.join(ROOT, 'jobs', 'juicefs-broker', 'monit'))
    assert_match(%r{start program "/var/vcap/jobs/juicefs-broker/bin/ctl start" with timeout 90 seconds$}, monit)
  end

  def test_default_mount_wait_stays_below_the_monit_start_timeout
    spec = YAML.load_file(File.join(ROOT, 'jobs', 'juicefs-broker', 'spec'))
    property = spec.fetch('properties').fetch('juicefs.broker.mount_ready_timeout')
    assert_equal 80, property['default']
    assert_operator property['default'], :<, 90
    assert_includes property['description'], '90 second start timeout in the monit file'
  end
end
